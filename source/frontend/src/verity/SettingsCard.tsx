import type { ComponentChildren } from "preact";

// The reference's .scard: a header with a title and a line of help, then the card's body.
export function SettingsCard({ id, title, text, cls = "", tools, children }: { id?: string; title: string; text?: ComponentChildren; cls?: string; tools?: ComponentChildren; children?: ComponentChildren }) {
  return (
    <section class={`scard ${cls}`.trim()} id={id} aria-labelledby={id ? `${id}-h` : undefined}>
      <div class="sc-h">
        <h2 id={id ? `${id}-h` : undefined}>{title}</h2>
        {text && <p>{text}</p>}
        {tools}
      </div>
      {children}
    </section>
  );
}
