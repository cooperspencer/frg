// Small conveniences; every page works without them.
(() => {
  const $ = (s, el = document) => el.querySelector(s);

  // live-preview theme changes in account settings before saving
  $("[data-theme-preview]")?.addEventListener("change", (e) => {
    const theme = e.target.value || e.target.dataset.themePreview;
    document.documentElement.dataset.theme = theme;
    const icon = $("link[rel=icon]");
    icon.href = icon.href.replace(/icon-[^/]+\.svg/, `icon-${theme}.svg`);
  });

  // "Done." belongs to the change just made, not to a reload
  if (location.search === "?saved") history.replaceState(null, "", location.pathname);

  // on a narrow screen, tabs scroll: show the current one
  for (const a of document.querySelectorAll(".tabs [aria-current]")) {
    const n = a.parentElement;
    if (a.offsetLeft + a.offsetWidth > n.offsetLeft + n.clientWidth) n.scrollLeft = a.offsetLeft - n.offsetLeft - 40;
  }

  // branch menu
  $("[data-nav]")?.addEventListener("change", (e) => {
    if (e.target.value.startsWith("/")) location.href = e.target.value;
  });

  // copy buttons
  for (const b of document.querySelectorAll("[data-copy]")) {
    b.addEventListener("click", async () => {
      try {
        await navigator.clipboard.writeText(b.dataset.copy);
        b.textContent = "Copied";
      } catch {
        // no clipboard on plain http: select the text instead
        getSelection().selectAllChildren(b.previousElementSibling);
        b.textContent = "Selected";
      }
      setTimeout(() => (b.textContent = "Copy"), 1500);
    });
  }

  // back to a form that didn't work, with what was typed in it
  $("[data-back]")?.addEventListener("click", (e) => {
    if (history.length > 1) { e.preventDefault(); history.back(); }
  });

  // "/" focuses the search box
  document.addEventListener("keydown", (e) => {
    if (e.key !== "/" || e.ctrlKey || e.metaKey || e.altKey || e.target.closest?.("input,select,textarea")) return;
    e.preventDefault();
    $("[data-hotkey]")?.focus();
  });

  // heatmap: also reflect the hovered or tapped day in the header (handy on touch/narrow screens)
  for (const g of document.querySelectorAll(".graph")) {
    const out = $("[data-heat-out]", g);
    if (!out) continue;
    const base = out.textContent;
    const show = (e) => {
      const tip = e.target.closest?.(".heat i[aria-label]")?.getAttribute("aria-label");
      if (tip) out.textContent = tip;
    };
    g.addEventListener("mouseover", show);
    g.addEventListener("click", show);
    $(".heat", g)?.addEventListener("mouseleave", () => { out.textContent = base; });
  }

  // the account menu closes on a click elsewhere and on Escape
  const menu = $(".menu");
  document.addEventListener("click", (e) => { if (menu?.open && !menu.contains(e.target)) menu.open = false; });
  menu?.addEventListener("keydown", (e) => {
    if (e.key === "Escape") { menu.open = false; $("summary", menu).focus(); }
  });

  for (const s of document.querySelectorAll("[data-submit]")) s.addEventListener("change", () => s.form.requestSubmit());

  const post = (url, data) => fetch(url, { method: "POST", body: new URLSearchParams(data), headers: { "X-Requested-With": "fetch" } });

  // passkeys: ask the server for a challenge, the device for an answer, and
  // send that with the form
  const b64 = (buf) => btoa(String.fromCharCode(...new Uint8Array(buf))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  const bytes = (s) => Uint8Array.from(atob(s.replace(/-/g, "+").replace(/_/g, "/")), (c) => c.charCodeAt(0));
  const ids = (l) => l?.map((c) => ({ ...c, id: bytes(c.id) }));
  const ask = async (create, o) => {
    const publicKey = { ...o, challenge: bytes(o.challenge) };
    if (create) {
      publicKey.user = { ...o.user, id: bytes(o.user.id) };
      publicKey.excludeCredentials = ids(o.excludeCredentials);
    } else publicKey.allowCredentials = ids(o.allowCredentials);
    const c = await navigator.credentials[create ? "create" : "get"]({ publicKey });
    const r = c.response, response = { clientDataJSON: b64(r.clientDataJSON) };
    if (create) {
      response.attestationObject = b64(r.attestationObject);
      response.transports = r.getTransports?.() ?? [];
    } else {
      response.authenticatorData = b64(r.authenticatorData);
      response.signature = b64(r.signature);
      if (r.userHandle) response.userHandle = b64(r.userHandle);
    }
    return JSON.stringify({ id: c.id, rawId: b64(c.rawId), type: c.type, response, clientExtensionResults: {} });
  };
  for (const f of document.querySelectorAll("[data-passkey]")) {
    if (!window.PublicKeyCredential || location.origin !== f.dataset.origin) continue;
    const create = f.dataset.passkey === "create", err = $("[data-passkey-err]", f), button = $("button", f);
    f.hidden = false;
    $("[data-passkey-off]")?.remove();
    f.addEventListener("submit", async (e) => {
      e.preventDefault();
      err.hidden = true; button.disabled = true;
      try {
        const res = create ? await post(location.pathname, { do: "passkey-options" }) : await post("/-/login/options", {});
        if (create && (res.status === 403 || res.redirected)) return location.assign("/-/verify?next=" + encodeURIComponent(location.pathname));
        if (!res.ok) throw new Error(create ? await res.text() : "The server didn't answer. Try again.");
        const { options, ticket } = await res.json();
        $("[name=credential]", f).value = await ask(create, options);
        $("[name=ticket]", f).value = ticket;
        f.submit();
      } catch (x) {
        err.textContent = x.name === "InvalidStateError" ? "This device already has a passkey for your account."
          : x.name === "NotAllowedError" ? "Nothing happened: it was cancelled, took too long, or there is no passkey for this site here."
          : x.message || "That didn't work.";
        err.hidden = false; button.disabled = false;
      }
    });
  }
  // coming back with the browser's back button: the button works again
  addEventListener("pageshow", () => document.querySelectorAll("[data-passkey] button").forEach((b) => (b.disabled = false)));

  // text boxes: Markdown preview, ctrl+enter sends
  const editor = (el) => {
    const text = $("textarea", el), pre = $(".edpre", el), write = $("[data-write]", el), show = $("[data-preview]", el);
    $(".edtabs", el).hidden = false;
    const mode = (preview) => {
      pre.hidden = !preview; text.hidden = preview;
      write.setAttribute("aria-pressed", !preview); show.setAttribute("aria-pressed", preview);
    };
    write.addEventListener("click", () => { mode(false); text.focus(); });
    show.addEventListener("click", async () => {
      pre.textContent = "Loading…"; mode(true);
      try {
        const res = await post("/-/preview", { body: text.value, repo: el.dataset.repo ?? "" });
        if (!res.ok || res.redirected) throw 0;
        pre.innerHTML = (await res.text()) || "Nothing to preview.";  // sanitized by the server
      } catch { pre.textContent = "The preview didn't load."; }
    });
    text.addEventListener("keydown", (e) => {
      if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) { e.preventDefault(); $("button.primary", text.form)?.click(); }
    });
  };
  document.querySelectorAll("[data-editor]").forEach(editor);

  // review comments on a line of a diff
  const form = $("[data-line-form]");
  if (form) for (const row of document.querySelectorAll("[data-line]")) {
    const b = document.createElement("button");
    b.type = "button"; b.className = "addc"; b.textContent = "+";
    b.setAttribute("aria-label", `Comment on line ${row.dataset.line}`);
    b.addEventListener("click", () => {
      if (row.nextElementSibling?.matches("[data-open]")) return $("textarea", row.nextElementSibling).focus();
      const tr = form.content.firstElementChild.cloneNode(true);
      tr.dataset.open = "";
      $("[name=path]", tr).value = row.closest("[data-file]").dataset.file;
      $("[name=line]", tr).value = row.dataset.line;
      $("[data-cancel]", tr).addEventListener("click", () => { tr.remove(); b.focus(); });
      editor($("[data-editor]", tr));
      row.after(tr);
      $("textarea", tr).focus();
    });
    $(".sg", row).append(b);
  }

  // drag cards between the columns of the board (without a mouse: the
  // column menu on the issue's page)
  const board = $("[data-board]");
  if (board) {
    let card = null;
    for (const c of board.querySelectorAll("[data-card]")) {
      c.draggable = true;
      c.addEventListener("dragstart", (e) => { card = c; c.classList.add("drag"); e.dataTransfer.effectAllowed = "move"; });
      c.addEventListener("dragend", () => { c.classList.remove("drag"); card = null; board.querySelectorAll(".over").forEach((l) => l.classList.remove("over")); });
    }
    for (const lane of board.querySelectorAll("[data-column]")) {
      lane.addEventListener("dragover", (e) => { if (card) { e.preventDefault(); lane.classList.add("over"); } });
      lane.addEventListener("dragleave", (e) => { if (!lane.contains(e.relatedTarget)) lane.classList.remove("over"); });
      lane.addEventListener("drop", async (e) => {
        if (!card) return;
        e.preventDefault();
        const others = [...lane.querySelectorAll("[data-card]")].filter((c) => c !== card);
        let index = others.findIndex((c) => { const r = c.getBoundingClientRect(); return e.clientY < r.top + r.height / 2; });
        if (index < 0) index = others.length;
        const res = await post(`${board.dataset.board}/${card.dataset.card}/move`, { column: lane.dataset.column, index }).catch(() => null);
        if (res && !res.ok) console.error("move:", await res.text());
        location.reload();
      });
    }
  }

  // code editor: Tab inserts indentation instead of leaving the textarea
  for (const ta of document.querySelectorAll("textarea[data-code-editor]")) {
    ta.addEventListener("keydown", (e) => {
      if (e.key !== "Tab" || e.ctrlKey || e.metaKey || e.altKey) return;
      e.preventDefault();
      const s = ta.selectionStart, end = ta.selectionEnd;
      ta.setRangeText("\t", s, end, "end");
    });
  }

  // running pipelines: fetch the page again and swap its live part
  const atEnd = (el) => el.scrollHeight - el.scrollTop - el.clientHeight < 40;
  const log = $("[data-live='1'] [data-log]");
  if (log) log.scrollTop = log.scrollHeight;
  const refresh = async () => {
    const live = $("[data-live='1']");
    if (!live) return;
    if (!document.hidden) {
      try {
        const res = await fetch(live.dataset.src || location.href);
        if (res.ok) {
          const next = $("[data-live]", new DOMParser().parseFromString(await res.text(), "text/html"));
          if (next && next.innerHTML !== live.innerHTML && getSelection().isCollapsed) {
            const old = $("[data-log]", live);
            const follow = !old || atEnd(old), top = old?.scrollTop ?? 0;
            const focus = document.activeElement?.getAttribute("href");
            live.replaceWith(next);
            const now = $("[data-log]", next);
            if (now) now.scrollTop = follow ? now.scrollHeight : top;
            if (focus) [...next.querySelectorAll("a")].find((a) => a.getAttribute("href") === focus)?.focus({ preventScroll: true });
          }
        }
      } catch {} // the server is restarting: try again
    }
    setTimeout(refresh, 2000);
  };
  setTimeout(refresh, 2000);

  // pipelines at work, in the tab of a repository: look again when somebody
  // comes back to the page, and now and then while there are any
  const active = $("[data-active]");
  if (active) {
    let timer, busy = false;
    const look = async () => {
      if (busy || document.hidden) return;
      busy = true;
      clearTimeout(timer);
      try {
        const res = await fetch(active.dataset.active);
        if (res.ok && !res.redirected) {
          const old = active.innerHTML;
          active.innerHTML = await res.text();  // made by the server, like the page
          if (active.innerHTML !== old) await checks();
        }
      } catch {} // the server is restarting: try again
      busy = false;
      if (active.firstElementChild) timer = setTimeout(look, 5000);
    };
    // The status of the latest commit, the checks of a pull request, and whether
    // it can be merged. Only of the version that is shown: nobody should merge
    // what they haven't seen.
    const checks = async () => {
      const parts = [...document.querySelectorAll("[data-ci]")].filter((el) => el.id);
      if (!parts.length) return;
      const res = await fetch(location.href);
      if (!res.ok) return;
      const doc = new DOMParser().parseFromString(await res.text(), "text/html");
      for (const el of parts) {
        const next = doc.getElementById(el.id);
        if (next?.dataset.ci === el.dataset.ci && !el.dataset.touched && !el.contains(document.activeElement)) el.replaceWith(next);
      }
    };
    document.addEventListener("change", (e) => { const el = e.target.closest("[data-ci]"); if (el) el.dataset.touched = "1"; });
    document.addEventListener("visibilitychange", look);
    addEventListener("focus", look);
    // a push or merge a moment ago may only start its pipelines now
    timer = setTimeout(look, 3000);
  }
})();
