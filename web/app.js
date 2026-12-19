"use strict";

function toast(msg, isErr) {
  const t = document.getElementById("toast");
  t.textContent = msg;
  t.className = "show" + (isErr ? " err" : "");
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => { t.className = ""; }, 4000);
}

async function post(url, body) {
  const res = await fetch(url, {
    method: "POST",
    headers: { "X-MrDNA": "1", "Content-Type": "application/json" },
    body: body ? JSON.stringify(body) : null,
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || "HTTP " + res.status);
  return data;
}

document.addEventListener("click", async (e) => {
  const btn = e.target.closest("button[data-post]");
  if (!btn || btn.disabled) return;
  if (btn.dataset.confirm && !confirm(btn.dataset.confirm)) return;
  btn.disabled = true;
  try {
    const r = await post(btn.dataset.post);
    toast(r.ok || "done");
    if (r.token) { showToken(r); return; } // Control: shown once, so no reload
    if (btn.dataset.go) { setTimeout(() => { location.href = btn.dataset.go; }, 1500); return; }
    setTimeout(() => location.reload(), /\/check$/.test(btn.dataset.post) ? 4000 : 2500);
  } catch (err) {
    toast(err.message, true);
    btn.disabled = false;
  }
});

async function saveSettings(form, reset) {
  const body = { Key: form.dataset.key };
  for (const f of ["Policy", "AutoLevel", "Track", "TagPattern", "ReleaseRepo", "Cooldown"]) {
    body[f] = reset ? "" : form.elements[f].value.trim();
  }
  try {
    const r = await post("/api/settings", body);
    toast(r.ok);
    setTimeout(() => location.reload(), 2500);
  } catch (err) {
    toast(err.message, true);
  }
}

document.addEventListener("submit", (e) => {
  const form = e.target.closest("form.settings-form");
  if (!form) return;
  e.preventDefault();
  saveSettings(form, false);
});

document.addEventListener("click", (e) => {
  const btn = e.target.closest("button[data-reset]");
  if (!btn) return;
  const form = btn.closest("form.settings-form");
  if (form && confirm("Reset " + form.dataset.key + " to its labels/defaults?")) saveSettings(form, true);
});

// ---- Mr-DNA Control: add a host, show its token once ----

function showToken(r) {
  const box = document.getElementById("tokenbox");
  if (!box) { prompt("Token for " + r.name + " (shown once):", r.token); return; }
  const url = box.dataset.url || location.origin;
  document.getElementById("tok-title").textContent = "Token for " + r.name;
  document.getElementById("tok-env").textContent =
    "MRDNA_CONTROL_URL=" + url + "\nMRDNA_CONTROL_TOKEN=" + r.token + "\nMRDNA_HOST_NAME=" + r.name + "\n";
  document.getElementById("tok-done").href = "/host/" + encodeURIComponent(r.name);
  box.hidden = false;
  box.scrollIntoView({ behavior: "smooth", block: "center" });
}

document.addEventListener("submit", async (e) => {
  const form = e.target.closest("form.addhost-form");
  if (!form) return;
  e.preventDefault();
  const btn = form.querySelector("button");
  btn.disabled = true;
  try {
    const r = await post("/api/hosts", { Name: form.elements.name.value.trim() });
    toast(r.ok);
    showToken(r);
    form.reset();
  } catch (err) {
    toast(err.message, true);
  }
  btn.disabled = false;
});

document.addEventListener("click", async (e) => {
  const btn = e.target.closest("button[data-copy]");
  if (!btn) return;
  try {
    await navigator.clipboard.writeText(document.getElementById(btn.dataset.copy).textContent);
    toast("Copied.");
  } catch {
    toast("Couldn't copy: select the text and copy it by hand.", true);
  }
});

// Control pages refresh themselves, unless you're in the middle of something.
if (document.body.dataset.refresh) {
  setInterval(() => {
    const box = document.getElementById("tokenbox");
    const busy = (box && !box.hidden) || document.querySelector("details[open]") ||
      ["INPUT", "SELECT", "TEXTAREA"].includes(document.activeElement && document.activeElement.tagName);
    if (!busy) location.reload();
  }, Number(document.body.dataset.refresh) * 1000);
}

// Keep the page fresh while a check or update is running.
if (document.querySelector(".p-applying") || /Checking…/.test(document.body.textContent)) {
  setTimeout(() => location.reload(), 5000);
}
