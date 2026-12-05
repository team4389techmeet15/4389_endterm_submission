import type { ComponentChildren } from "preact";

export interface Column {
  label: ComponentChildren;
  cls?: string;
}

// The reference's .tbl: a header row of columns and the caller's body rows.
export function Table({ columns, children }: { columns: Column[]; children?: ComponentChildren }) {
  return (
    <table class="tbl">
      <thead>
        <tr>
          {columns.map((c, i) => (
            <th key={i} class={c.cls}>{c.label}</th>
          ))}
        </tr>
      </thead>
      <tbody>{children}</tbody>
    </table>
  );
}
