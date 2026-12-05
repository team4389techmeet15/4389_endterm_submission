// Paints the payment card into a texture without HTML parsing or external resource loads.
export function capturePaymentLayer(layer: HTMLElement, width: number, height: number, scale: number): HTMLCanvasElement {
  const canvas = document.createElement("canvas");
  canvas.width = Math.max(1, Math.round(width * scale));
  canvas.height = Math.max(1, Math.round(height * scale));
  const ctx = canvas.getContext("2d");
  if (!ctx) throw new Error("Payment texture unavailable");
  ctx.scale(scale, scale);
  const origin = layer.getBoundingClientRect();
  paintElement(ctx, layer, origin, true);
  return canvas;
}

// Paints visible boxes and their text in document order, including clipped card contents.
function paintElement(ctx: CanvasRenderingContext2D, element: Element, origin: DOMRect, root = false): void {
  const style = getComputedStyle(element);
  if (style.display === "none" || style.visibility === "hidden" || (!root && style.opacity === "0")) return;
  const box = element.getBoundingClientRect();
  if (!box.width || !box.height || box.bottom < origin.top || box.top > origin.bottom) return;
  const x = box.left - origin.left, y = box.top - origin.top;
  const radius = Math.min(parseFloat(style.borderRadius) || 0, box.width / 2, box.height / 2);
  ctx.save();
  if (!root) ctx.globalAlpha *= Number(style.opacity);
  ctx.beginPath();
  ctx.roundRect(x, y, box.width, box.height, radius);
  ctx.fillStyle = style.backgroundColor;
  ctx.fill();
  if (style.backgroundImage.startsWith("radial-gradient")) {
    const colors = style.backgroundImage.match(/rgba?\([^)]+\)/g) ?? [];
    if (colors.length > 1) {
      const gradient = ctx.createRadialGradient(x + box.width * .3, y + box.height * .2, 0, x + box.width * .3, y + box.height * .2, Math.max(box.width, box.height));
      colors.forEach((color, i) => gradient.addColorStop(i / (colors.length - 1), color));
      ctx.fillStyle = gradient;
      ctx.fill();
    }
  }
  const borders = [
    [style.borderTopWidth, style.borderTopColor, x, y, x + box.width, y],
    [style.borderRightWidth, style.borderRightColor, x + box.width, y, x + box.width, y + box.height],
    [style.borderBottomWidth, style.borderBottomColor, x, y + box.height, x + box.width, y + box.height],
    [style.borderLeftWidth, style.borderLeftColor, x, y, x, y + box.height],
  ] as const;
  if (borders.every(([size]) => size === style.borderTopWidth) && parseFloat(style.borderTopWidth)) {
    ctx.strokeStyle = style.borderTopColor;
    ctx.lineWidth = parseFloat(style.borderTopWidth);
    ctx.stroke();
  } else for (const [size, color, x1, y1, x2, y2] of borders) {
    if (!parseFloat(size)) continue;
    ctx.beginPath(); ctx.moveTo(x1, y1); ctx.lineTo(x2, y2);
    ctx.strokeStyle = color; ctx.lineWidth = parseFloat(size); ctx.stroke();
  }
  ctx.beginPath(); ctx.roundRect(x, y, box.width, box.height, radius);
  if (["hidden", "clip", "auto", "scroll"].includes(style.overflow)) ctx.clip();
  if (element instanceof SVGSVGElement) paintSVG(ctx, element, x, y);
  else if (element instanceof HTMLCanvasElement && element.width && element.height) ctx.drawImage(element, x, y, box.width, box.height);
  else if (element instanceof HTMLInputElement || element instanceof HTMLSelectElement) {
    const value = element instanceof HTMLSelectElement ? element.selectedOptions[0]?.textContent ?? "" : element.value;
    ctx.save(); ctx.beginPath(); ctx.rect(x, y, box.width, box.height); ctx.clip();
    ctx.font = `${style.fontStyle} ${style.fontWeight} ${style.fontSize} ${style.fontFamily}`;
    ctx.fillStyle = style.color; ctx.textBaseline = "middle";
    ctx.textAlign = style.textAlign === "right" ? "right" : "left";
    ctx.fillText(value, style.textAlign === "right" ? x + box.width - parseFloat(style.paddingRight) : x + parseFloat(style.paddingLeft), y + box.height / 2);
    ctx.restore();
  }
  else {
    for (const child of element.childNodes) {
      if (child.nodeType === Node.TEXT_NODE && child.textContent?.trim()) paintText(ctx, child, style, origin);
      else if (child instanceof Element) paintElement(ctx, child, origin);
    }
  }
  ctx.restore();
}

// Uses browser text ranges to preserve the rendered line wrapping and font positions.
function paintText(ctx: CanvasRenderingContext2D, text: Node, style: CSSStyleDeclaration, origin: DOMRect): void {
  const value = text.textContent ?? "";
  const range = document.createRange();
  ctx.fillStyle = style.color;
  ctx.font = `${style.fontStyle} ${style.fontWeight} ${style.fontSize} ${style.fontFamily}`;
  ctx.textBaseline = "alphabetic";
  const descent = ctx.measureText("Mg").fontBoundingBoxDescent ?? parseFloat(style.fontSize) * .2;
  let start = 0;
  while (start < value.length) {
    range.setStart(text, start);
    range.setEnd(text, start + 1);
    const first = range.getBoundingClientRect();
    let end = start + 1;
    while (end < value.length) {
      range.setStart(text, end);
      range.setEnd(text, end + 1);
      if (Math.abs(range.getBoundingClientRect().top - first.top) > 1) break;
      end++;
    }
    range.setStart(text, start);
    range.setEnd(text, end);
    const box = range.getBoundingClientRect();
    let line = value.slice(start, end).replace(/\s+/g, " ");
    if (style.textTransform === "uppercase") line = line.toUpperCase();
    ctx.fillText(line, box.left - origin.left, box.bottom - origin.top - descent);
    start = end;
  }
}

// Draws the app's trusted inline SVG token and confirmation icons into the texture.
function paintSVG(ctx: CanvasRenderingContext2D, svg: SVGSVGElement, x: number, y: number): void {
  const box = svg.getBoundingClientRect();
  const view = svg.viewBox.baseVal;
  if (!view.width || !view.height) return;
  ctx.save();
  ctx.translate(x, y);
  ctx.scale(box.width / view.width, box.height / view.height);
  ctx.translate(-view.x, -view.y);
  const draw = (element: Element): void => {
    const style = getComputedStyle(element);
    ctx.save();
    if (element instanceof SVGGraphicsElement) {
      const matrix = element.transform.baseVal.consolidate()?.matrix;
      if (matrix) ctx.transform(matrix.a, matrix.b, matrix.c, matrix.d, matrix.e, matrix.f);
    }
    const path = new Path2D(element.getAttribute("d") ?? "");
    if (element.tagName === "circle") path.arc(Number(element.getAttribute("cx")), Number(element.getAttribute("cy")), Number(element.getAttribute("r")), 0, Math.PI * 2);
    if (element.tagName === "rect") path.roundRect(Number(element.getAttribute("x")), Number(element.getAttribute("y")), Number(element.getAttribute("width")), Number(element.getAttribute("height")), Number(element.getAttribute("rx")) || 0);
    if (style.fill !== "none") { ctx.globalAlpha *= Number(style.fillOpacity); ctx.fillStyle = style.fill; ctx.fill(path); }
    if (style.stroke !== "none") { ctx.strokeStyle = style.stroke; ctx.lineWidth = parseFloat(style.strokeWidth); ctx.lineCap = style.strokeLinecap as CanvasLineCap; ctx.lineJoin = style.strokeLinejoin as CanvasLineJoin; ctx.stroke(path); }
    if (element.tagName === "use") {
      const href = element.getAttribute("href");
      const symbol = href?.startsWith("#") ? document.getElementById(href.slice(1)) : null;
      if (symbol) for (const child of symbol.children) draw(child);
    } else for (const child of element.children) draw(child);
    ctx.restore();
  };
  for (const child of svg.children) draw(child);
  ctx.restore();
}
