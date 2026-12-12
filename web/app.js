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
    setTimeout(() => location.reload(), btn.dataset.post === "/api/check" ? 4000 : 2500);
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

// Keep the page fresh while a check or update is running.
if (document.querySelector(".p-applying") || /Checking…/.test(document.body.textContent)) {
  setTimeout(() => location.reload(), 5000);
}
