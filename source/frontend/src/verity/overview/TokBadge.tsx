// Badge colour and glyph per token, as the reference's TOK table.
const TOK: Record<string, [string, string]> = {
  ETH: ["#627eea", "eth"],
  WETH: ["#3c3c3d", "eth"],
  USDC: ["#2775ca", "$"],
  LINK: ["#e08a12", "L"],
  ARB: ["#0ea5e9", "A"],
  OP: ["#e5342f", "OP"],
  UNI: ["#e0468f", "U"],
  USDT: ["#0d9488", "₮"],
  Others: ["#55575e", "•••"],
};

// The reference's tokBadge(): a round token mark with its glyph.
export function TokBadge({ sym, size = 22 }: { sym: string; size?: number }) {
  const [bg, g] = TOK[sym] ?? ["#55575e", (sym || "?").slice(0, 1)];
  return (
    <span class={`tkb${sym === "WETH" ? " w" : ""}`} style={{ "--tb": bg, fontSize: `${size}px` } as never} title={sym}>
      {g === "eth" ? (
        <svg viewBox="0 0 24 24" style={{ width: "62%", height: "62%" }}><use href="#eth" /></svg>
      ) : (
        <b style={{ fontSize: `${g.length > 2 ? 0.3 : g.length > 1 ? 0.36 : 0.5}em` }}>{g}</b>
      )}
    </span>
  );
}
