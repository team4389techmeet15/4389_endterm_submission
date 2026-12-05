import type { JSX } from "preact";

type ButtonProps = JSX.ButtonHTMLAttributes<HTMLButtonElement> & {
  variant?: "pri" | "ghost" | "danger";
  sm?: boolean;
  disabled?: boolean;
  busy?: boolean;
};

// The reference's .btn, with its pri, ghost, danger and sm variants; busy disables it while a call runs.
export function Button({ variant, sm, busy, disabled, class: extra, type, ...rest }: ButtonProps) {
  const cls = ["btn", variant, sm ? "sm" : "", typeof extra === "string" ? extra : ""].filter(Boolean).join(" ");
  return <button type={type ?? "button"} class={cls} disabled={disabled || busy} aria-busy={busy ? "true" : undefined} {...rest} />;
}
