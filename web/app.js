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
  btn.disabled = true;
  try {
    const r = await post(btn.dataset.post);
    toast(r.ok || "done");
    setTimeout(() => location.reload(), btn.dataset.post === "/api/check" ? 4000 : 1500);
  } catch (err) {
    toast(err.message, true);
    btn.disabled = false;
  }
});

document.addEventListener("change", async (e) => {
  const form = e.target.closest("form.policy");
  if (!form) return;
  try {
    await post("/api/policy", {
      Key: form.dataset.key,
      Policy: form.elements.policy.value,
      AutoLevel: form.elements.autolevel.value,
    });
    toast("Policy saved for " + form.dataset.key);
    setTimeout(() => location.reload(), 800);
  } catch (err) {
    toast(err.message, true);
  }
});

// Keep the page fresh while a check or update is running.
if (document.querySelector(".p-applying") || /Checking…/.test(document.body.textContent)) {
  setTimeout(() => location.reload(), 5000);
}
