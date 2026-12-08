// Package fastcgi sends one request to a FastCGI server, such as a PHP-FPM
// pool, and returns its output. It implements only what that needs.
package fastcgi

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"time"
)

const (
	version       = 1
	beginRequest  = 1
	endRequest    = 3
	params        = 4
	stdin         = 5
	stdout        = 6
	stderr        = 7
	responderRole = 1
	requestID     = 1
	maxContent    = 65535
	maxOutput     = 1 << 20
)

// Response is what the application wrote, CGI headers included in Stdout.
type Response struct {
	Stdout, Stderr []byte
	ExitStatus     uint32
}

// Do sends a request with the given parameters and no body over network
// (for example "unix") to address, waiting at most timeout for the reply.
func Do(network, address string, parameters map[string]string, timeout time.Duration) (Response, error) {
	connection, err := net.DialTimeout(network, address, timeout)
	if err != nil {
		return Response{}, err
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(timeout)); err != nil {
		return Response{}, err
	}
	var request bytes.Buffer
	// Role and flags: a responder that closes the connection afterwards.
	writeRecord(&request, beginRequest, []byte{0, responderRole, 0, 0, 0, 0, 0, 0})
	encoded, err := encodeParams(parameters)
	if err != nil {
		return Response{}, err
	}
	for len(encoded) > 0 {
		n := min(len(encoded), maxContent)
		writeRecord(&request, params, encoded[:n])
		encoded = encoded[n:]
	}
	writeRecord(&request, params, nil)
	writeRecord(&request, stdin, nil)
	if _, err := connection.Write(request.Bytes()); err != nil {
		return Response{}, err
	}
	return readResponse(bufio.NewReader(connection))
}

func writeRecord(w *bytes.Buffer, kind byte, content []byte) {
	padding := (8 - len(content)%8) % 8
	header := []byte{version, kind, 0, requestID, 0, 0, byte(padding), 0}
	binary.BigEndian.PutUint16(header[4:], uint16(len(content)))
	w.Write(header)
	w.Write(content)
	w.Write(make([]byte, padding))
}

func encodeParams(parameters map[string]string) ([]byte, error) {
	var b bytes.Buffer
	names := make([]string, 0, len(parameters))
	for name := range parameters {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		value := parameters[name]
		if len(name) > maxContent || len(value) > maxContent {
			return nil, fmt.Errorf("parameter %s is too long", name)
		}
		writeLength(&b, len(name))
		writeLength(&b, len(value))
		b.WriteString(name)
		b.WriteString(value)
	}
	return b.Bytes(), nil
}

func writeLength(b *bytes.Buffer, n int) {
	if n < 128 {
		b.WriteByte(byte(n))
		return
	}
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(n)|1<<31)
	b.Write(length[:])
}

func readResponse(r io.Reader) (Response, error) {
	var response Response
	for {
		var header [8]byte
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return response, fmt.Errorf("read FastCGI response: %w", err)
		}
		length := int(binary.BigEndian.Uint16(header[4:]))
		content := make([]byte, length+int(header[6]))
		if _, err := io.ReadFull(r, content); err != nil {
			return response, fmt.Errorf("read FastCGI response: %w", err)
		}
		content = content[:length]
		switch header[1] {
		case stdout:
			response.Stdout = appendLimited(response.Stdout, content)
		case stderr:
			response.Stderr = appendLimited(response.Stderr, content)
		case endRequest:
			if length < 5 {
				return response, errors.New("short FastCGI end of request")
			}
			response.ExitStatus = binary.BigEndian.Uint32(content)
			if content[4] != 0 {
				return response, fmt.Errorf("FastCGI request refused (status %d)", content[4])
			}
			return response, nil
		}
	}
}

func appendLimited(output, content []byte) []byte {
	return append(output, content[:min(len(content), maxOutput-len(output))]...)
}
