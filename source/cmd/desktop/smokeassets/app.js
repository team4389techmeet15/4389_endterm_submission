const pingStatus = document.getElementById("ping-status");
const noticeStatus = document.getElementById("notice-status");
const pingBtn = document.getElementById("ping-btn");

window.__alLastNotice = null;
window.__alNotices = [];
function handleNotice(notice) {
  window.__alLastNotice = notice;
  window.__alNotices.push(notice);
  if (window.__alNotices.length > 50) {
    window.__alNotices.shift();
  }
  if (noticeStatus && notice && typeof notice === "object") {
    const kind = typeof notice.kind === "string" ? notice.kind : "unknown";
    const echo =
      notice.payload && typeof notice.payload.echo === "string"
        ? notice.payload.echo
        : "";
    noticeStatus.textContent = echo ? `${kind} (${echo})` : kind;
  }
}
window.__alReceiveNotice = handleNotice;
if (Array.isArray(window.__alPendingNotices)) {
  const pending = window.__alPendingNotices.splice(0);
  for (const n of pending) {
    handleNotice(n);
  }
}

async function invokeAPI(method, params) {
  const handler =
    window.webkit &&
    window.webkit.messageHandlers &&
    window.webkit.messageHandlers.api;
  if (!handler) {
    throw new Error("native bridge unavailable");
  }
  const raw = await handler.postMessage(JSON.stringify({ method, params }));
  const parsed = JSON.parse(raw);
  if (!parsed || !parsed.ok) {
    const msg =
      parsed && parsed.error && parsed.error.message
        ? parsed.error.message
        : "request failed";
    throw new Error(msg);
  }
  return parsed.result;
}

async function runPing() {
  if (pingStatus) {
    pingStatus.textContent = "sending...";
  }
  try {
    const res = await invokeAPI("Ping", { echo: "smoke", emitNotice: true });
    if (pingStatus) {
      pingStatus.textContent = `ok (${res.platform} ${res.appVersion})`;
    }
  } catch (err) {
    if (pingStatus) {
      pingStatus.textContent = `error: ${err instanceof Error ? err.message : String(err)}`;
    }
  }
}

if (pingBtn) {
  pingBtn.addEventListener("click", () => {
    void runPing();
  });
}

void runPing();
