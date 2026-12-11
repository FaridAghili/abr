// Abr panel: small progressive enhancements. Pages work without it, apart
// from live output, which needs EventSource.
(() => {
  "use strict";
  const $ = (sel, root = document) => root.querySelector(sel);
  const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];
  const csrf = () => $('meta[name="csrf-token"]')?.content || "";

  // htmx sends the CSRF token with every request.
  document.addEventListener("htmx:configRequest", (e) => {
    e.detail.headers["X-CSRF-Token"] = csrf();
  });

  // Dialog buttons: native command/commandfor where supported, else this.
  if (!("commandForElement" in HTMLButtonElement.prototype)) {
    document.addEventListener("click", (e) => {
      const button = e.target.closest("button[commandfor]");
      if (!button) return;
      const target = document.getElementById(button.getAttribute("commandfor"));
      if (!(target instanceof HTMLDialogElement)) return;
      const command = button.getAttribute("command");
      if (command === "show-modal") target.showModal();
      if (command === "close" || command === "request-close") target.close();
    });
  }
  // Light dismiss for dialogs where closedby is unsupported.
  if (!("closedBy" in HTMLDialogElement.prototype)) {
    const outside = (e, d) => {
      const r = d.getBoundingClientRect();
      return e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom;
    };
    document.addEventListener("pointerdown", (e) => {
      const d = e.target instanceof HTMLDialogElement && e.target.getAttribute("closedby") === "any" ? e.target : null;
      if (d) d.dataset.pressedOutside = outside(e, d) ? "1" : "";
    });
    document.addEventListener("pointerup", (e) => {
      const d = e.target instanceof HTMLDialogElement && e.target.getAttribute("closedby") === "any" ? e.target : null;
      if (d && d.dataset.pressedOutside && outside(e, d)) d.close();
    });
  }

  // Seconds as "8s" or "1m 05s".
  const elapsed = (seconds) => seconds < 60 ? seconds + "s" : Math.floor(seconds / 60) + "m " + String(seconds % 60).padStart(2, "0") + "s";

  // Navigation: a bar at the top shows the next page is loading, and after
  // a few seconds a note says so, so a slow server does not look stuck.
  let navTimer = 0;
  const startNav = () => {
    const root = document.documentElement;
    root.dataset.navigating = "1";
    clearInterval(navTimer);
    const started = Date.now();
    navTimer = setInterval(() => {
      const s = Math.round((Date.now() - started) / 1000);
      if (s < 3) return;
      root.dataset.navigating = "slow";
      const text = $("[data-nav-text]");
      if (text) text.textContent = (s < 20 ? "Still loading… " : "The server is slow; still waiting… ") + elapsed(s);
    }, 1000);
  };
  const stopNav = () => {
    clearInterval(navTimer);
    delete document.documentElement.dataset.navigating;
  };
  window.addEventListener("pageshow", stopNav);
  document.addEventListener("click", (e) => {
    const a = e.target.closest("a[href]");
    if (!a || e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    if ((a.target && a.target !== "_self") || a.hasAttribute("download") || a.hasAttribute("hx-get")) return;
    const url = new URL(a.href, location.href);
    if (url.origin !== location.origin) return;
    if (url.pathname === location.pathname && url.search === location.search && url.hash) return;
    startNav();
  });

  // Forms submit once; the button shows that work started.
  document.addEventListener("submit", (e) => {
    const form = e.target;
    if (!(form instanceof HTMLFormElement) || e.defaultPrevented) return;
    if (!form.matches("[hx-get], [hx-post]")) startNav();
    if (form.method.toLowerCase() !== "post") return;
    if (form.dataset.submitted) {
      e.preventDefault();
      return;
    }
    form.dataset.submitted = "1";
    const button = e.submitter || $("button[type=submit], button:not([type])", form);
    if (button) {
      button.setAttribute("aria-disabled", "true");
      const spinner = document.createElement("span");
      spinner.className = "spinner";
      button.prepend(spinner);
    }
    // A page restored from the back/forward cache can submit again.
    window.addEventListener("pageshow", () => {
      delete form.dataset.submitted;
      $$(".spinner", form).forEach((s) => s.remove());
      $$("[aria-disabled]", form).forEach((b) => b.removeAttribute("aria-disabled"));
    }, { once: true });
  });

  // Times are sent in UTC and shown in the browser's time zone.
  const timeFormat = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
  const localTimes = (root) => {
    $$("time[data-local]", root).forEach((t) => {
      const d = new Date(t.getAttribute("datetime"));
      if (!isNaN(d)) {
        t.textContent = timeFormat.format(d);
        t.title = d.toLocaleString();
      }
    });
  };

  // Copy buttons copy their target's text.
  document.addEventListener("click", async (e) => {
    const button = e.target.closest("[data-copy]");
    if (!button) return;
    const target = document.getElementById(button.dataset.copy);
    if (!target) return;
    try {
      await navigator.clipboard.writeText((target.value ?? target.textContent).trim());
      const label = button.getAttribute("aria-label") || "";
      button.setAttribute("aria-label", "Copied");
      button.classList.add("text-good");
      setTimeout(() => {
        button.setAttribute("aria-label", label);
        button.classList.remove("text-good");
      }, 1400);
    } catch {
      /* Clipboard needs HTTPS and permission; selecting the text still works. */
    }
  });

  // Deploy order: move an app up or down; hidden inputs keep the order.
  document.addEventListener("click", (e) => {
    const button = e.target.closest("[data-move]");
    if (!button) return;
    const item = button.closest("li");
    if (button.dataset.move === "up" && item.previousElementSibling) item.parentNode.insertBefore(item, item.previousElementSibling);
    if (button.dataset.move === "down" && item.nextElementSibling) item.parentNode.insertBefore(item.nextElementSibling, item);
    if (button.dataset.move === "remove") item.remove();
    renumber(item.parentNode);
    button.focus();
  });
  const renumber = (list) => {
    if (!list) return;
    $$(".step-num", list).forEach((n, i) => (n.textContent = String(i + 1)));
  };
  document.addEventListener("click", (e) => {
    const button = e.target.closest("[data-add-to]");
    if (!button) return;
    const list = document.getElementById(button.dataset.addTo);
    const template = document.getElementById("order-item");
    if (!list || !template) return;
    const item = template.content.firstElementChild.cloneNode(true);
    $("input", item).value = button.dataset.app;
    $(".order-name", item).textContent = button.dataset.app;
    list.append(item);
    renumber(list);
    button.remove();
  });

  // Live job output, resumed from the last offset after reconnects.
  const streamJob = (el) => {
    const output = $("[data-output]", el);
    const source = new EventSource(el.dataset.stream + "?offset=" + encodeURIComponent(el.dataset.offset || "0"));
    const pinned = () => output.scrollHeight - output.scrollTop - output.clientHeight < 80;
    // Below the output: how long since the job last printed, so a quiet
    // build step does not look stuck.
    let lastOutput = Date.now();
    const runningText = $("[data-running-text]", el);
    const quiet = runningText && setInterval(() => {
      const s = Math.round((Date.now() - lastOutput) / 1000);
      runningText.textContent = s < 10 ? "Running…" : "Still running; no new output for " + elapsed(s) + ". Builds and backups can be quiet for minutes.";
    }, 1000);
    source.addEventListener("output", (e) => {
      lastOutput = Date.now();
      const stick = pinned() || window.innerHeight + window.scrollY >= document.body.scrollHeight - 80;
      // Text continues the last log block instead of starting a new one.
      const parts = document.createElement("template");
      parts.innerHTML = e.data;
      for (const node of [...parts.content.childNodes]) {
        const last = output.lastElementChild;
        if (node.nodeName === "PRE" && last && last.nodeName === "PRE") last.append(...node.childNodes);
        else output.append(node);
      }
      $$(".job-waiting", el).forEach((w) => w.remove());
      localTimes(output);
      if (stick) {
        output.scrollTop = output.scrollHeight;
        window.scrollTo({ top: document.body.scrollHeight });
      }
    });
    // The duration counts up while the job runs.
    const duration = $("[data-duration][data-started]", el);
    const started = duration ? new Date(duration.dataset.started) : null;
    const clock = started && setInterval(() => {
      duration.textContent = "running " + elapsed(Math.max(0, Math.round((Date.now() - started) / 1000)));
    }, 1000);
    source.addEventListener("done", (e) => {
      source.close();
      clearInterval(clock);
      clearInterval(quiet);
      $$("[data-running]", el).forEach((r) => (r.hidden = true));
      const result = JSON.parse(e.data);
      const status = $("[data-status]", el);
      if (status) {
        status.className = "badge " + ({ succeeded: "badge-good", failed: "badge-bad", interrupted: "badge-warn" }[result.status] || "badge-muted");
        status.textContent = result.status[0].toUpperCase() + result.status.slice(1);
      }
      const duration = $("[data-duration]", el);
      if (duration) duration.textContent = result.duration;
      $$(".job-waiting", el).forEach((w) => w.remove());
      const box = $(result.status === "succeeded" ? "[data-on-success]" : "[data-on-failure]", el);
      if (box) {
        if (result.status !== "succeeded") $("[data-error]", box).textContent = result.error || "The command ended without a result.";
        box.hidden = false;
        const next = $("[data-next]", el);
        if (next && result.next && result.status === "succeeded") {
          next.href = result.next;
          next.querySelector("span").textContent = result.nextLabel || "Continue";
          next.hidden = false;
        }
      }
      document.title = (result.status === "succeeded" ? "✓ " : "✗ ") + document.title.replace(/^[✓✗] /, "");
    });
  };

  // Deferred sections load after the page: they count the seconds, say when
  // a command takes unusually long, and offer to try again when it fails.
  const deferred = (el) => {
    const loading = $("[data-loading]", el);
    const note = $("[data-elapsed]", el);
    const failure = $("[data-deferred-error]", el);
    const hint = note ? note.textContent : "";
    let timer = 0;
    const start = () => {
      const started = Date.now();
      el.setAttribute("aria-busy", "true");
      clearInterval(timer);
      timer = setInterval(() => {
        if (!el.isConnected) return clearInterval(timer);
        const s = Math.round((Date.now() - started) / 1000);
        if (s < 2 || !note) return;
        const text = s < 20 ? hint : s < 60 ? "Still working; this can take a minute on a busy server." : "This is taking unusually long. Keep waiting, or reload the page to start again.";
        note.textContent = text + " · " + elapsed(s);
      }, 1000);
    };
    const fail = (reason) => {
      clearInterval(timer);
      el.removeAttribute("aria-busy");
      if (!failure) return;
      loading.hidden = true;
      $("[data-deferred-reason]", failure).textContent = reason;
      failure.hidden = false;
    };
    el.addEventListener("htmx:responseError", (e) => {
      const xhr = e.detail.xhr;
      const text = (xhr.responseText || "").trim();
      fail(text && text.length < 300 && !text.startsWith("<") ? text.charAt(0).toUpperCase() + text.slice(1) + "." : "The server answered with error " + xhr.status + ".");
    });
    el.addEventListener("htmx:sendError", () => fail("The server did not answer. Check the connection and try again."));
    el.addEventListener("htmx:timeout", () => fail("The server took too long to answer."));
    $("[data-retry]", el)?.addEventListener("click", () => {
      failure.hidden = true;
      loading.hidden = false;
      if (note) note.textContent = hint;
      start();
      htmx.trigger(el, "retry");
    });
    start();
  };

  // Follow an app's journal while the page is open.
  const followLogs = (button) => {
    const target = document.getElementById(button.dataset.follow);
    let source = null;
    const stop = () => {
      source?.close();
      source = null;
      button.setAttribute("aria-pressed", "false");
      button.querySelector("span").textContent = "Follow live";
    };
    button.addEventListener("click", () => {
      if (source) return stop();
      target.innerHTML = '<pre class="log log-live" data-follow-output></pre>';
      const pre = $("[data-follow-output]", target);
      const service = $('select[name="service"]', button.form || document);
      source = new EventSource(button.dataset.url + (service && service.value ? "?service=" + encodeURIComponent(service.value) : ""));
      button.setAttribute("aria-pressed", "true");
      button.querySelector("span").textContent = "Stop following";
      source.onmessage = (e) => {
        const stick = pre.scrollHeight - pre.scrollTop - pre.clientHeight < 80;
        pre.insertAdjacentHTML("beforeend", e.data + "\n");
        if (stick) pre.scrollTop = pre.scrollHeight;
      };
      source.addEventListener("end", stop);
    });
    window.addEventListener("pagehide", stop);
  };

  // Chart readout: the nearest sample under the pointer.
  const unitText = (v, unit) => {
    if (unit === "B") {
      const units = ["B", "KB", "MB", "GB", "TB"];
      let i = 0;
      while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
      return v.toFixed(v < 10 && i > 0 ? 1 : 0) + " " + units[i];
    }
    return (Math.round(v * 10) / 10) + (unit || "");
  };
  const chart = (svg) => {
    const points = (svg.dataset.chart || "").split(",").filter(Boolean).map((p) => p.split(":").map(Number));
    if (!points.length) return;
    const start = Number(svg.dataset.start), end = Number(svg.dataset.end);
    const wrap = svg.closest(".chart-wrap");
    const tip = document.createElement("div");
    tip.className = "chart-tip";
    tip.hidden = true;
    wrap.append(tip);
    const cursor = $(".chart-cursor", svg);
    const show = (clientX) => {
      const box = svg.getBoundingClientRect();
      const t = start + ((clientX - box.left) / box.width) * (end - start);
      let best = points[0];
      for (const p of points) if (Math.abs(p[0] - t) < Math.abs(best[0] - t)) best = p;
      const x = ((best[0] - start) / (end - start)) * 600;
      cursor.setAttribute("x1", x);
      cursor.setAttribute("x2", x);
      tip.hidden = false;
      tip.style.left = ((best[0] - start) / (end - start)) * box.width + "px";
      tip.textContent = unitText(best[1], svg.dataset.unit) + " · " + timeFormat.format(new Date(best[0] * 1000));
    };
    svg.addEventListener("pointermove", (e) => show(e.clientX));
    svg.addEventListener("pointerleave", () => {
      tip.hidden = true;
      cursor.setAttribute("x1", -10);
      cursor.setAttribute("x2", -10);
    });
  };

  // Backup and restore forms show fields for the chosen option.
  const toggles = (el) => {
    const [name, wanted] = el.dataset.showWhen.split("=");
    const form = el.closest("form");
    const update = () => {
      const checked = $(`[name="${name}"]:checked`, form) || $(`select[name="${name}"]`, form);
      el.hidden = !checked || checked.value !== wanted;
      // Hidden fields are neither required nor sent.
      $$("input, select, textarea", el).forEach((f) => (f.disabled = el.hidden));
    };
    form.addEventListener("change", update);
    update();
  };

  // Restore picks: clicking an archive fills the path field.
  document.addEventListener("click", (e) => {
    const pick = e.target.closest("[data-pick]");
    if (!pick) return;
    const input = document.getElementById(pick.dataset.target);
    if (input) {
      input.value = pick.dataset.pick;
      input.focus();
    }
  });

  // Scrolling tabs start at the current one and fade where more tabs hide.
  const tabStrip = (tabs) => {
    const current = $('[aria-current="page"]', tabs);
    if (current) tabs.scrollLeft = current.offsetLeft - (tabs.clientWidth - current.offsetWidth) / 2;
    const edges = () => {
      const start = tabs.scrollLeft > 4;
      const end = tabs.scrollLeft + tabs.clientWidth < tabs.scrollWidth - 4;
      if (start || end) tabs.dataset.more = start && end ? "both" : start ? "start" : "end";
      else delete tabs.dataset.more;
    };
    tabs.addEventListener("scroll", edges, { passive: true });
    window.addEventListener("resize", edges);
    edges();
  };

  // Each element is set up once, also when htmx loads the page again.
  const each = (selector, root, fn) => {
    const found = $$(selector, root);
    if (root instanceof Element && root.matches(selector)) found.unshift(root);
    found.forEach((el) => {
      if (el.dataset.ready) return;
      el.dataset.ready = "1";
      fn(el);
    });
  };
  const init = (root) => {
    localTimes(root);
    each("[data-show-when]", root, (el) => toggles(el));
    each("[data-stream]", root, streamJob);
    each("[data-deferred]", root, deferred);
    each(".tabs", root, tabStrip);
    each("[data-follow]", root, followLogs);
    each("svg.chart", root, chart);
    each("[data-autoclose]", root, (t) => setTimeout(() => t.remove(), 5000));
  };
  document.addEventListener("DOMContentLoaded", () => init(document));
  document.addEventListener("htmx:load", (e) => init(e.detail.elt));
})();
