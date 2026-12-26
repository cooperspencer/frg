// Small conveniences; every page works without them.
(() => {
  const $ = (s, el = document) => el.querySelector(s);

  // theme picker: remembered in a cookie, so the server renders with it
  $("[data-theme-pick]")?.addEventListener("change", (e) => {
    const name = e.target.value;
    document.documentElement.dataset.theme = name;
    const secure = location.protocol === "https:" ? ";secure" : "";
    document.cookie = `frg_theme=${encodeURIComponent(name)};path=/;max-age=31536000;samesite=lax${secure}`;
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

  // filter the repository list
  const filter = $("[data-filter]");
  filter?.addEventListener("input", () => {
    const words = filter.value.toLowerCase().split(/\s+/).filter(Boolean);
    let shown = 0;
    for (const li of document.querySelectorAll("[data-filter-text]")) {
      li.hidden = !words.every((w) => li.dataset.filterText.includes(w));
      if (!li.hidden) shown++;
    }
    const none = $("[data-filter-empty]");
    if (none) none.hidden = shown > 0;
  });

  // the account menu closes on a click elsewhere and on Escape
  const menu = $(".menu");
  document.addEventListener("click", (e) => { if (menu?.open && !menu.contains(e.target)) menu.open = false; });
  menu?.addEventListener("keydown", (e) => {
    if (e.key === "Escape") { menu.open = false; $("summary", menu).focus(); }
  });

  for (const s of document.querySelectorAll("[data-submit]")) s.addEventListener("change", () => s.form.requestSubmit());

  const post = (url, data) => fetch(url, { method: "POST", body: new URLSearchParams(data), headers: { "X-Requested-With": "fetch" } });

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

  // running pipelines: fetch the page again and swap its live part
  const atEnd = (el) => el.scrollHeight - el.scrollTop - el.clientHeight < 40;
  const log = $("[data-live='1'] [data-log]");
  if (log) log.scrollTop = log.scrollHeight;
  const refresh = async () => {
    const live = $("[data-live='1']");
    if (!live) return;
    if (!document.hidden) {
      try {
        const res = await fetch(location.href);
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
})();
