(() => {
  const key = "tether.ui.mode";
  const requested = new URLSearchParams(location.search).get("ui");
  let saved = "";
  try { saved = localStorage.getItem(key) || ""; } catch {}
  let mode = requested === "tone" || requested === "classic" ? requested : saved === "tone" ? "tone" : "classic";
  const root = document.documentElement;
  if (requested === "tone" || requested === "classic") {
    try { localStorage.setItem(key, mode); } catch {}
  }
  const appearanceKey = "tether.ui.appearance";
  const normalizeAppearance = (value) => value === "light" || value === "dark" ? value : "system";
  let appearance = "system";
  try { appearance = normalizeAppearance(localStorage.getItem(appearanceKey)); } catch {}
  const dark = matchMedia("(prefers-color-scheme: dark)");
  const palette = () => {
    const scheme = appearance === "system" ? (dark.matches ? "dark" : "light") : appearance;
    root.dataset.appearance = appearance;
    root.dataset.colorScheme = scheme;
    if (mode === "tone") root.dataset.toneMode = scheme;
    else delete root.dataset.toneMode;
    const night = scheme === "dark";
    for (const meta of document.querySelectorAll('meta[name="theme-color"]')) {
      meta.content = mode === "tone" ? (night ? "#111110" : "#f7f7f5") : (night ? "#141414" : "#F3F3F3");
    }
    const schemeMeta = document.querySelector('meta[name="color-scheme"]');
    if (schemeMeta) schemeMeta.content = scheme;
  };
  dark.addEventListener("change", palette);
  document.addEventListener("tether-appearance-request", (event) => {
    if (!["system", "light", "dark"].includes(event.detail)) return;
    appearance = event.detail;
    try { localStorage.setItem(appearanceKey, appearance); } catch {}
    palette();
    document.dispatchEvent(new Event("tether-appearance-changed"));
  });
  window.addEventListener("storage", (event) => {
    if (event.key !== appearanceKey && event.key !== null) return;
    try { if (event.storageArea !== localStorage) return; } catch { return; }
    appearance = normalizeAppearance(event.newValue);
    palette();
    document.dispatchEvent(new Event("tether-appearance-changed"));
  });
  const apply = () => {
    root.dataset.ui = mode;
    root.classList.toggle("tone-app", mode === "tone");
    if (mode === "tone") root.dataset.toneCjk = "system";
    else delete root.dataset.toneCjk;
    for (const id of ["tone-system", "tone-fonts", "tone-adapter"]) {
      const sheet = document.getElementById(id);
      if (sheet) sheet.media = mode === "tone" ? "all" : "not all";
    }
    palette();
  };
  apply();
  let shown;
  const update = () => {
    shown = new URL(location.href);
    const toggle = document.getElementById("ui-switch");
    if (!toggle) return;
    const destination = new URL(location.href);
    destination.searchParams.set("ui", mode === "tone" ? "classic" : "tone");
    toggle.href = destination.href;
    // Pointerdown and focus refresh the URL. Keep the hit target intact until click.
    const label = mode === "tone" ? "经典" : "Tone";
    const text = toggle.querySelector("span");
    if (text.textContent !== label) text.textContent = label;
    toggle.setAttribute("aria-label", mode === "tone" ? "切换到经典界面" : "切换到 Tone 新界面");
    toggle.title = mode === "tone" ? "切换到经典界面，保留当前页面" : "切换到 Tone 新界面，保留当前页面";
  };
  document.addEventListener("tether-ui-request", (event) => {
    if (event.detail !== "tone" && event.detail !== "classic") return;
    mode = event.detail;
    try { localStorage.setItem(key, mode); } catch {}
    apply();
    update();
    document.dispatchEvent(new Event("tether-ui-changed"));
  });
  window.addEventListener("popstate", () => {
    const previous = shown;
    const next = new URLSearchParams(location.search).get("ui");
    if ((next === "tone" || next === "classic") && next !== mode) {
      document.dispatchEvent(new CustomEvent("tether-ui-request", { detail: next }));
    }
    // Moving across ?ui= entries is not a fragment-only navigation. Browsers
    // send popstate without hashchange; route the changed fragment once here.
    if (previous && previous.search !== location.search && previous.hash !== location.hash) {
      window.dispatchEvent(new HashChangeEvent("hashchange", { oldURL: previous.href, newURL: location.href }));
    }
  });
  document.addEventListener("DOMContentLoaded", () => {
    update();
    document.getElementById("ui-switch")?.addEventListener("pointerdown", update);
    document.getElementById("ui-switch")?.addEventListener("focus", update);
  }, { once: true });
  window.addEventListener("hashchange", update);
})();
