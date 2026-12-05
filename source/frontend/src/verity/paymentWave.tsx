import { render } from "preact";
import { WaveController, type WaveOptions } from "./distortionWave";
import { capturePaymentLayer } from "./waveCapture";

const PALETTE = {
  colors: [[22, 104, 255], [141, 184, 255], [222, 228, 242], [61, 132, 255], [176, 196, 236], [96, 152, 255], [242, 245, 252]],
  ahead: [204, 222, 255],
  behind: [20, 86, 228],
};

// Reveals the wallet handoff with the reference's centre distortion shader and timing.
export function paymentWave(button: HTMLButtonElement): void {
  if (window.matchMedia("(prefers-reduced-motion: reduce)").matches) return;
  const card = button.closest<HTMLElement>(".rcard");
  if (!card || !card.isConnected) return;
  const box = card.getBoundingClientRect();
  if (box.width < 40 || box.height < 40) return;
  const root = document.createElement("div");
  root.className = "payment-wave pw-root";
  root.setAttribute("aria-hidden", "true");
  root.inert = true;
  root.style.borderRadius = getComputedStyle(card).borderRadius;
  Object.assign(root.style, { left: `${box.left}px`, top: `${box.top}px`, width: `${box.width}px`, height: `${box.height}px` });
  const content = document.createElement("div");
  content.dataset.dwLayer = "content";
  const picture = card.cloneNode(true) as HTMLElement;
  picture.classList.add("in-pane");
  const originals = card.querySelectorAll<HTMLInputElement | HTMLSelectElement>("input, select");
  picture.querySelectorAll<HTMLInputElement | HTMLSelectElement>("input, select").forEach((field, index) => { field.value = originals[index]?.value ?? field.value; });
  for (const element of [picture, ...picture.querySelectorAll("*")]) {
    element.removeAttribute("id");
    element.removeAttribute("aria-label");
    element.classList.remove("pressing");
  }
  const source = picture.querySelector<HTMLElement>(".hold") ?? picture;
  const label = source.querySelector("span:last-child");
  if (label) label.textContent = "Hold to confirm";
  content.appendChild(picture);
  const revealed = document.createElement("div");
  revealed.dataset.dwLayer = "revealed";
  revealed.style.opacity = "0";
  const batchRecipients = [...card.querySelectorAll<HTMLSelectElement>(".batch-person select")];
  const amount = batchRecipients.length ? `${batchRecipients.length} payments` : `${card.querySelector<HTMLInputElement>(".amt input")?.value ?? ""} ${card.querySelector(".amt .review-amount > span:last-child")?.textContent ?? ""}`;
  const recipient = batchRecipients.length ? batchRecipients.map((item) => item.selectedOptions[0]?.textContent?.split(" · ")[0]).join(" and ") : card.querySelector<HTMLSelectElement>(".rc-row select")?.selectedOptions[0]?.textContent?.split(" · ")[0];
  render(<div class="rcard pw-rc">
    <span class="pw-ck"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="m6 12.5 4 4 8-9" /></svg></span>
    <span class="pw-t">Review confirmed</span>
    <span class="pw-a">{amount}</span>
    <span class="pw-s">to <b>{recipient}</b></span>
    <span class="pw-n"><i />Continue in your wallet</span>
  </div>, revealed);
  root.append(content, revealed);
  document.body.appendChild(root);

  let wave: WaveController | null = null;
  let frame = 0;
  let finished = false;
  let fadeTimer = 0;
  const end = (): void => {
    if (finished) return;
    finished = true;
    cancelAnimationFrame(frame);
    clearTimeout(fadeTimer);
    clearTimeout(deadline);
    window.removeEventListener("resize", end);
    window.removeEventListener("pagehide", end);
    root.classList.add("out");
    window.setTimeout(() => {
      wave?.destroy();
      render(null, revealed);
      root.remove();
    }, 450);
  };
  const deadline = window.setTimeout(end, 6000);
  window.addEventListener("resize", end);
  window.addEventListener("pagehide", end, { once: true });
  const follow = (): void => {
    const target = card.isConnected ? card : document.querySelector<HTMLElement>(".xp-b .rcard.in-pane");
    if (target) {
      const position = target.getBoundingClientRect();
      root.style.left = `${position.left}px`;
      root.style.top = `${position.top}px`;
    }
    if (!finished) frame = requestAnimationFrame(follow);
  };
  try {
    wave = new WaveController(root, content, revealed);
    const options: WaveOptions = {
      type: "center", palette: PALETTE, source, revealed: false, live: false, prewarm: false,
      capture: ({ slot, width, height, scale }) => capturePaymentLayer(slot === "content" ? content : revealed, width, height, scale),
      onFinish: (shown) => { if (shown) fadeTimer = window.setTimeout(end, 1500); },
    };
    wave.update(options);
    frame = requestAnimationFrame(follow);
    void wave.prepare().then(() => {
      if (finished || !wave) return;
      if (!wave.debug.webgl || !wave.debug.content.ready || !wave.debug.revealed.ready) { end(); return; }
      root.dataset.waveRenderer = "webgl";
      wave.update({ ...options, revealed: true });
    }).catch(end);
  } catch { end(); }
}
