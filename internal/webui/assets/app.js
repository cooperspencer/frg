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

  // what a template put into the title is where to go on, not what to type before
  const first = $("input[name=title][autofocus]");
  if (first?.value) first.setSelectionRange(first.value.length, first.value.length);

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

  // The command palette: ctrl+k finds the page's actions and tabs and any
  // repository, "/" only repositories; ctrl+/ goes to the code search box.
  // On a Mac it is ⌘ instead of ctrl, which moves the cursor there.
  const pal = $("[data-palette]"), code = $("[data-code-search]");
  if (pal?.showModal && code) {
    const mac = /^(Mac|iP)/.test(navigator.platform);
    const mod = (key) => (mac ? "⌘" : "Ctrl ") + key;
    for (const k of document.querySelectorAll("[data-mod]")) k.textContent = mod(k.dataset.mod);
    const input = $("input", pal), list = $("[role=listbox]", pal), note = $("[role=status]", pal);
    let commands = [], repos = [], items = [];
    let only = false;                 // repositories only
    let at = 0, moved = false;        // the selected item, and whether somebody chose it
    let busy = false, go = false;     // repositories are on their way, and enter was pressed meanwhile
    let problem = "", timer, request;

    // what the page links to anyway, so pages need nothing to take part
    const collect = () => {
      const links = (sel, kind) => [...document.querySelectorAll(sel)].map((a) => ({
        kind, href: a.href, label: (a.firstElementChild?.matches("b,span") ? a.firstChild : a).textContent.trim(),
      }));
      const all = [
        ...links("main a.btn:not([rel])", "Action").filter((c, _, l) => c.label.length > 1 && l.filter((o) => o.label === c.label).length === 1),
        ...links(".rhead .ract a", "Action"),
        ...links(".rhead .tabs a:not([aria-current])", "Go to"),
        { kind: "General", label: "Find a repository", hint: "/", run: () => show(true) },
        { kind: "General", label: code.placeholder, hint: mod("/"), run: searchCode },
        { kind: "General", label: "Home", href: "/" },
        ...links(".me>a, .me .menu a", "General"),
      ];
      return all.filter((c, i) => c.label && all.findIndex((o) => o.label === c.label && o.href === c.href) === i);
    };
    const choose = () => list.children[at]?.click();
    const select = (i) => {
      at = items.length ? (i + items.length) % items.length : 0;
      [...list.children].forEach((el, n) => el.setAttribute("aria-selected", n === at));
      if (items.length) input.setAttribute("aria-activedescendant", "pal-" + at);
      else input.removeAttribute("aria-activedescendant");
      list.children[at]?.scrollIntoView({ block: "nearest" });
    };
    const draw = () => {
      const q = input.value.trim(), words = q.toLowerCase().split(/\s+/);
      const hit = (c) => { const text = `${c.label} ${c.desc ?? ""}`.toLowerCase(); return words.every((w) => text.includes(w)); };
      const was = moved && items[at], found = repos.filter(hit);
      items = [...(only ? [] : commands.filter(hit)), ...found];
      if (q) {
        const to = new URLSearchParams(new FormData(code.form));
        to.set("q", q);
        items.push({ kind: "Code", label: `${code.placeholder} for “${q}”`, href: "/-/search?" + to });
      }
      list.replaceChildren(...items.map((c, i) => {
        const el = document.createElement(c.href ? "a" : "button");
        if (c.href) el.href = c.href; else el.type = "button";
        el.id = "pal-" + i; el.tabIndex = -1;
        el.setAttribute("role", "option");
        for (const [tag, text] of [["b", c.label], ["span", c.desc ?? ""], ["small", c.kind], ["kbd", c.hint]]) {
          if (text === undefined) continue;
          const part = document.createElement(tag);
          part.textContent = text;
          el.append(part);
        }
        el.addEventListener("click", (e) => {
          if (e.ctrlKey || e.metaKey || e.shiftKey) return; // a new tab: stay open
          pal.close();
          c.run?.();
        });
        return el;
      }));
      select(was ? Math.max(items.findIndex((c) => c.label === was.label && c.href === was.href), 0) : 0);
      note.textContent = problem || (busy || found.length || !only ? "" : "No repository matches.");
    };
    const load = async () => {
      const mine = request = new AbortController();
      let got = [], why = "";
      try {
        const res = await fetch("/-/repos?" + new URLSearchParams({ q: input.value.trim() }), { signal: mine.signal });
        if (res.redirected) why = "Sign in to find repositories.";
        else if (!res.ok) throw 0;
        else got = (await res.json()).map((r) => ({ kind: "Repository", label: r.name, desc: r.description, href: r.path }));
      } catch { why = "The repositories didn't load."; }
      if (mine !== request) return; // more was typed, or the palette closed
      repos = got; problem = why; busy = false;
      draw();
      if (go && !problem) choose();
      go = false;
    };
    const look = (wait) => {
      clearTimeout(timer);
      request?.abort(); request = null;
      busy = true; go = moved = false; problem = "";
      timer = setTimeout(load, wait);
      draw();
    };
    const show = (justRepos) => {
      only = justRepos;
      commands = collect(); repos = [];
      input.value = "";
      input.placeholder = only ? "Find a repository…" : "Type a command or repository…";
      input.setAttribute("aria-label", only ? "Find a repository" : "Find a command or repository");
      if (!pal.open) pal.showModal();
      input.focus();
      look(0);
    };
    const searchCode = () => { pal.close(); code.focus(); code.select(); };

    input.addEventListener("input", () => look(120));
    input.addEventListener("keydown", (e) => {
      if (e.isComposing) return;
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        moved = true; go = false;
        select(at + (e.key === "ArrowDown" ? 1 : -1));
      } else if (e.key === "Enter") {
        e.preventDefault();
        // typed faster than the server answers: don't open what an older search found
        if (busy && !moved && !commands.includes(items[at])) go = true;
        else choose();
      }
    });
    pal.addEventListener("click", (e) => { if (e.target === pal) pal.close(); }); // beside it
    pal.addEventListener("close", () => {
      if (pal.open) return; // this event comes late: it is open again
      clearTimeout(timer); request?.abort(); request = null;
    });
    const opener = $("[data-palette-open]");
    opener.hidden = false;
    opener.addEventListener("click", () => show(false));
    document.addEventListener("keydown", (e) => {
      if (e.altKey || e.isComposing) return;
      const held = mac ? e.metaKey && !e.ctrlKey : e.ctrlKey && !e.metaKey;
      if (held && !e.shiftKey && e.key.toLowerCase() === "k") {
        e.preventDefault();
        if (pal.open) pal.close(); else show(false);
      } else if (held && e.key === "/") { // with shift on some keyboards
        e.preventDefault();
        searchCode();
      } else if (e.key === "/" && !e.ctrlKey && !e.metaKey && !pal.open && !e.target.closest?.("input,select,textarea")) {
        e.preventDefault();
        show(true);
      }
    });
  }

  // graphs: also reflect the hovered or tapped day in the header (handy on touch/narrow screens)
  for (const g of document.querySelectorAll(".graph")) {
    const out = $("[data-heat-out]", g);
    if (!out) continue;
    const base = out.textContent;
    const show = (e) => {
      const tip = e.target.closest?.(".heat i[aria-label]")?.getAttribute("aria-label") ?? $("title", e.target.closest?.(".days g") ?? out)?.textContent;
      if (tip) out.textContent = tip;
    };
    g.addEventListener("mouseover", show);
    g.addEventListener("click", show);
    $(".heat,.days", g)?.addEventListener("mouseleave", () => { out.textContent = base; });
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
    const pick = $("input[type=file]", el);
    if (pick) files(el, text, pick, () => mode(false));
  };

  // files: chosen, pasted or dropped ones are uploaded at once, and their
  // Markdown is put where the cursor is. Without this, the form sends them.
  const files = (el, text, pick, writing) => {
    const note = $(".edfiles [role=status]", el), max = Number(pick.dataset.max), hint = note.textContent;
    const url = "/" + el.dataset.repo.split("/").map(encodeURIComponent).join("/") + "/attachments";
    let busy = 0, n = 0;
    note.textContent = ["or paste or drop them here", hint].filter(Boolean).join(", ");
    const replace = (was, now) => {
      const at = text.value.indexOf(was);
      if (at >= 0) text.setRangeText(now, at, at + was.length, "preserve");
    };
    const add = async (list) => {
      writing();
      const todo = [...list].map((file) => {
        const mark = `[Uploading ${file.name.replace(/[[\]\\]/g, "_")} (${++n})…]()`, at = text.selectionEnd;
        const before = at && text.value[at - 1] !== "\n" ? "\n" : "";
        text.setRangeText(before + mark + "\n", text.selectionStart, at, "end");
        return [file, mark];
      });
      const failed = [];
      busy++; note.textContent = "Uploading…";
      for (const [file, mark] of todo) {
        try {
          if (max && file.size > max) throw new Error(`it is larger than allowed (${hint})`);
          const data = new FormData();
          data.append("file", file, file.name || "file");
          const res = await fetch(url, { method: "POST", body: data, headers: { "X-Requested-With": "fetch" } });
          if (res.redirected) throw new Error("sign in again first");
          if (!res.ok) throw new Error(await res.text());
          replace(mark, (await res.json()).markdown);
        } catch (e) {
          replace(mark + "\n", ""); replace(mark, "");
          failed.push(`${file.name}: ${e.message.trim()}`);
        }
      }
      busy--;
      note.textContent = failed.length ? `Not uploaded: ${failed.join("; ")}` : busy ? "Uploading…" : "Uploaded. Remove the line to remove a file.";
      note.classList.toggle("bad-t", failed.length > 0);
    };
    pick.addEventListener("change", () => { const list = [...pick.files]; pick.value = ""; if (list.length) add(list); });
    text.addEventListener("paste", (e) => { // text that comes with a picture of itself, as from a spreadsheet, stays text
      const d = e.clipboardData;
      if (d.files.length && !d.types.includes("text/plain")) { e.preventDefault(); add(d.files); }
    });
    const has = (e) => e.dataTransfer?.types.includes("Files");
    el.addEventListener("dragover", (e) => { if (has(e)) { e.preventDefault(); el.classList.add("over"); } });
    el.addEventListener("dragleave", (e) => { if (!el.contains(e.relatedTarget)) el.classList.remove("over"); });
    el.addEventListener("drop", (e) => { if (has(e)) { e.preventDefault(); el.classList.remove("over"); add(e.dataTransfer.files); } });
    text.form.addEventListener("submit", (e) => { if (busy) { e.preventDefault(); note.textContent = "Wait until the files are uploaded…"; } });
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
      $("[data-suggest]", tr).addEventListener("click", () => { // replace the text in the block with the better line
        const t = $("textarea", tr), code = $(".src", row).textContent.replace(/\n$/, "");
        const fence = "`".repeat(Math.max(3, ...(code.match(/`+/g) || []).map((s) => s.length + 1)));
        const start = (t.value ? t.value.replace(/\n*$/, "\n\n") : "") + fence + "suggestion\n";
        t.value = start + code + "\n" + fence + "\n";
        t.focus(); t.setSelectionRange(start.length, start.length + code.length);
      });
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
