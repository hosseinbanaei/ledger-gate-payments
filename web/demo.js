// Runs the dashboard in the page: navigations and forms go to the Go program instead of a server.
(async () => {
  const store = "ledgergate-demo";
  const go = new Go();
  try {
    const packed = await fetch("/demo.bin");
    if (!packed.ok) throw new Error(`demo.bin: ${packed.status}`);
    const unpacked = new Response(packed.body.pipeThrough(new DecompressionStream("gzip")), { headers: { "Content-Type": "application/wasm" } });
    const wasm = await WebAssembly.instantiateStreaming(unpacked, go.importObject);
    go.run(wasm.instance);
  } catch (error) {
    document.getElementById("loading").textContent = "The demo could not be loaded. Reload the page to try again.";
    throw error;
  }

  const load = () => { try { return sessionStorage.getItem(store) || ""; } catch { return memory; } };
  let memory = "";
  const save = (state) => { memory = state; try { sessionStorage.setItem(store, state); } catch { /* storage blocked */ } };

  function show(method, path, body, history_) {
    const page = ledgerGate(method, path, body, load());
    save(page.state);
    const parsed = new DOMParser().parseFromString(page.html, "text/html");
    document.title = parsed.title;
    document.body.replaceWith(parsed.body);
    if (history_) history[history_](null, "", page.path);
    if (history_ === "pushState") scrollTo(0, 0);
  }

  const ours = (url) => url.origin === location.origin && url.pathname.startsWith("/dashboard/");

  addEventListener("click", (event) => {
    if (event.target.closest("[data-reset]")) {
      sessionStorage.removeItem(store);
      location.assign("/dashboard/");
      return;
    }
    const link = event.target.closest("a[href]");
    if (!link || event.button || event.ctrlKey || event.metaKey || event.shiftKey) return;
    if (link.getAttribute("href").startsWith("#") || !ours(new URL(link.href))) return;
    event.preventDefault();
    show("GET", link.pathname + link.search, "", "pushState");
  });
  addEventListener("submit", (event) => {
    event.preventDefault();
    const form = event.target;
    show("POST", new URL(form.action).pathname, new URLSearchParams(new FormData(form)).toString(), "pushState");
  });
  addEventListener("popstate", () => show("GET", location.pathname + location.search, "", null));

  const start = location.pathname.startsWith("/dashboard/") ? location.pathname + location.search : "/dashboard/";
  show("GET", start, "", "replaceState");
})();
