import type { ComponentChildren } from "preact";

// The reference's .panel card with its .sh header row: a title and optional tools on the right.
export function Panel({ id, title, icon, tools, children }: { id?: string; title?: ComponentChildren; icon?: ComponentChildren; tools?: ComponentChildren; children?: ComponentChildren }) {
  return (
    <section class="panel" id={id}>
      {(title || tools) && (
        <div class="sh">
          {title && <h3>{icon}{title}</h3>}
          {tools}
        </div>
      )}
      {children}
    </section>
  );
}
