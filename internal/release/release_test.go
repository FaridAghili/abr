package release

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestIDsSortByBuildTimeAndNameTheirCommit(t *testing.T) {
	commit := strings.Repeat("ab", 20)
	first, err := NewID(time.Date(2026, 12, 8, 10, 15, 0, 0, time.UTC), commit)
	if err != nil {
		t.Fatal(err)
	}
	second, _ := NewID(time.Date(2026, 12, 9, 1, 0, 0, 0, time.FixedZone("x", 3600)), commit)
	if first != "20261208T101500Z-abababababab" || !ValidID(first) || !(first < second) {
		t.Fatal(first, second)
	}
	if _, err := NewID(time.Now(), "HEAD"); err == nil {
		t.Fatal("invalid commit accepted")
	}
	if id, ok := ID(Target(first)); !ok || id != first {
		t.Fatal(id)
	}
	for _, target := range []string{"/srv/apps/x/releases/" + first, "releases/../etc", "releases/" + first + "/public", first} {
		if _, ok := ID(target); ok {
			t.Fatalf("accepted %q", target)
		}
	}
	built, err := Time(first)
	if err != nil || !built.Equal(time.Date(2026, 12, 8, 10, 15, 0, 0, time.UTC)) {
		t.Fatal(built, err)
	}
}

func TestPruneKeepsNewestAndServing(t *testing.T) {
	ids := []string{"20260101T000000Z-000000000001", "20260102T000000Z-000000000002", "20260103T000000Z-000000000003", "20260104T000000Z-000000000004", "20260105T000000Z-000000000005"}
	if got := Prune(ids, ids[4], 3); !slices.Equal(got, []string{ids[1], ids[0]}) {
		t.Fatal(got)
	}
	// After a rollback the serving release is older than the newest ones.
	if got := Prune(ids, ids[0], 3); !slices.Equal(got, []string{ids[2], ids[1]}) {
		t.Fatal(got)
	}
	if got := Prune(ids[:2], ids[1], 3); len(got) != 0 {
		t.Fatal(got)
	}
	if previous, ok := Previous(ids, ids[3]); !ok || previous != ids[2] {
		t.Fatal(previous)
	}
	if _, ok := Previous(ids, ids[0]); ok {
		t.Fatal("oldest release has a previous one")
	}
}

func TestKeptCoversSharedRebuiltAndReleasePaths(t *testing.T) {
	for _, path := range []string{"vendor/", "node_modules/", "public/build/", "public/hot", "public/storage", "bootstrap/cache/packages.php", ".output/", "storage/app/public/x.pdf", ".env", "auth.json", "releases/", "current", ".data/kv/", ".rr.yaml"} {
		if !Kept(path, true) {
			t.Errorf("%s not kept", path)
		}
	}
	for _, path := range []string{"public/uploads/", "public/favicon.ico", ".env.backup", "vendors/", "storage-old/"} {
		if Kept(path, true) {
			t.Errorf("%s kept", path)
		}
	}
	if Kept("storage/", false) {
		t.Error("Nuxt storage is not shared")
	}
}
