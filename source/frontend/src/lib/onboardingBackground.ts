const SVG_NS = "http://www.w3.org/2000/svg";
const RING_SCALES = [.62, .78, .96, 1.16, 1.4, 1.68];
type Point = { x: number; y: number };
type Ring = { length: number; points: Point[]; position: number; direction: number; speed: number };

// Draws the reference background and returns its animation and listener cleanup.
export function startOnboardingBackground(lines: SVGSVGElement, glow: HTMLCanvasElement): () => void {
  let ctx: CanvasRenderingContext2D | null = null;
  try { ctx = glow.getContext("2d"); } catch {}
  const reduced = matchMedia("(prefers-reduced-motion: reduce)");
  let rings: Ring[] = [];
  let dpr = 1;
  let frame = 0;
  let previous = 0;

  function element<K extends keyof SVGElementTagNameMap>(tag: K, attributes: Record<string, string>): SVGElementTagNameMap[K] {
    const node = document.createElementNS(SVG_NS, tag);
    for (const [key, value] of Object.entries(attributes)) node.setAttribute(key, value);
    return node;
  }

  function rebuild(): void {
    const width = innerWidth, height = innerHeight;
    const cx = width / 2, cy = height / 2, base = Math.min(width, height);
    lines.setAttribute("viewBox", `0 0 ${width} ${height}`);
    const defs = element("defs", {});
    const filter = element("filter", { id: `${lines.id}-soft`, x: "-10%", y: "-10%", width: "120%", height: "120%" });
    filter.append(element("feGaussianBlur", { stdDeviation: "3" }));
    defs.append(filter);
    const crisp = element("g", {});
    const halo = element("g", { class: "halo", filter: `url(#${lines.id}-soft)` });
    const paths = RING_SCALES.map((scale, i) => {
      const a = base * scale / 2, r = base * scale * .3;
      const path = element("path", {
        "data-ring": String(i), transform: `translate(${cx} ${cy}) rotate(45)`,
        d: `M${-a + r} ${-a}H${a - r}Q${a} ${-a} ${a} ${-a + r}V${a - r}Q${a} ${a} ${a - r} ${a}H${-a + r}Q${-a} ${a} ${-a} ${a - r}V${-a + r}Q${-a} ${-a} ${-a + r} ${-a}Z`,
        "stroke-opacity": (1 - i * .12).toFixed(2),
      });
      crisp.append(path);
      return path;
    });
    for (const direction of [-1, 1]) crisp.append(element("line", {
      x1: String(cx - base * direction), y1: String(cy - base), x2: String(cx + base * direction), y2: String(cy + base),
    }));
    halo.append(...Array.from(crisp.children, (child) => child.cloneNode(true)));
    lines.replaceChildren(defs, halo, crisp);
    rings = paths.map((path, i) => {
      const length = path.getTotalLength();
      const points = Array.from({ length: 721 }, (_, n) => {
        const p = path.getPointAtLength(length * n / 720);
        return { x: cx + (p.x - p.y) * Math.SQRT1_2, y: cy + (p.x + p.y) * Math.SQRT1_2 };
      });
      return { length, points, position: length * ((i * .37) % 1), direction: i % 2 ? -1 : 1, speed: 46 + i * 9 };
    });
    dpr = Math.min(2, devicePixelRatio || 1);
    glow.width = Math.round(width * dpr);
    glow.height = Math.round(height * dpr);
    previous = 0;
  }

  function point(ring: Ring, position: number): Point {
    const f = ((position % ring.length) + ring.length) % ring.length / ring.length * 720;
    const n = Math.floor(f), mix = f - n;
    const a = ring.points[n]!, b = ring.points[Math.min(720, n + 1)]!;
    return { x: a.x + (b.x - a.x) * mix, y: a.y + (b.y - a.y) * mix };
  }

  function draw(now: number): void {
    frame = 0;
    if (!ctx) return;
    const light = document.documentElement.dataset.theme === "light";
    const rgb = light ? "22,104,255" : "90,150,255";
    const dt = previous ? Math.min(.05, (now - previous) / 1000) : 1 / 60;
    previous = now;
    ctx.setTransform(1, 0, 0, 1, 0, 0);
    ctx.clearRect(0, 0, glow.width, glow.height);
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.lineCap = "butt";
    ctx.lineJoin = "round";
    for (const ring of rings) {
      ring.position += ring.direction * ring.speed * dt;
      let last = point(ring, ring.position);
      for (let n = 1; n <= 140; n++) {
        const fraction = n / 140;
        const next = point(ring, ring.position - ring.direction * ring.length * .2 * fraction);
        const alpha = Math.pow(1 - fraction, 1.6) * (light ? .13 : .2);
        ctx.beginPath(); ctx.moveTo(last.x, last.y); ctx.lineTo(next.x, next.y);
        ctx.strokeStyle = `rgba(${rgb},${(alpha * .35).toFixed(3)})`;
        ctx.lineWidth = 6;
        ctx.stroke();
        ctx.strokeStyle = `rgba(${rgb},${alpha.toFixed(3)})`;
        ctx.lineWidth = 1.4;
        ctx.stroke();
        last = next;
      }
    }
    frame = requestAnimationFrame(draw);
  }

  function stop(): void {
    cancelAnimationFrame(frame);
    frame = 0;
    previous = 0;
  }

  function sync(): void {
    stop();
    if (!ctx) return;
    if (!document.hidden && !reduced.matches) frame = requestAnimationFrame(draw);
    else ctx.clearRect(0, 0, glow.width, glow.height);
  }

  rebuild();
  sync();
  const resize = () => { rebuild(); sync(); };
  window.addEventListener("resize", resize);
  document.addEventListener("visibilitychange", sync);
  reduced.addEventListener("change", sync);
  window.addEventListener("pagehide", stop);
  window.addEventListener("pageshow", sync);
  return () => {
    stop();
    window.removeEventListener("resize", resize);
    document.removeEventListener("visibilitychange", sync);
    reduced.removeEventListener("change", sync);
    window.removeEventListener("pagehide", stop);
    window.removeEventListener("pageshow", sync);
  };
}
