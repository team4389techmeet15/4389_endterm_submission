const HUES = ["#3d84ff", "#8f8cf7", "#5aa8ff", "#a78bfa", "#6f8cff", "#7c9cff"];

// The reference's hashStr (FNV-1a), which picks the hue.
function hashOf(name: string): number {
  let h = 2166136261;
  for (let i = 0; i < name.length; i++) {
    h ^= name.charCodeAt(i);
    h = Math.imul(h, 16777619);
  }
  return h >>> 0;
}

// The first letter or digit of the first two words, so "Bob (sister)" shows "BS", not "B(".
function initials(name: string): string {
  return name
    .split(/\s+/)
    .map((w) => /[\p{L}\p{N}]/u.exec(w)?.[0] ?? "")
    .filter(Boolean)
    .slice(0, 2)
    .join("")
    .toUpperCase();
}

// The reference's contact avatar (av): initials on a hue chosen from the name.
export function ContactAvatar({ name, cls = "" }: { name: string; cls?: string }) {
  return (
    <span class={`cav ${cls}`} style={{ "--c": HUES[hashOf(name) % HUES.length] }}>
      {initials(name)}
    </span>
  );
}
