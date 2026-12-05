import type { ComponentChildren, JSX } from "preact";
import { Button as RefButton } from "./Button";

type Variant = "primary" | "secondary" | "quiet" | "destructive" | "destructive-quiet";

type Props = Omit<JSX.ButtonHTMLAttributes<HTMLButtonElement>, "size" | "loading"> & {
  variant?: Variant;
  size?: "sm" | "md" | "lg";
  busy?: boolean;
  icon?: ComponentChildren;
  disabled?: boolean;
};

const REF_VARIANT: Record<Variant, "pri" | "ghost" | "danger" | undefined> = {
  primary: "pri",
  secondary: undefined,
  quiet: "ghost",
  destructive: "danger",
  "destructive-quiet": "danger",
};

function variantProp(variant: Variant): { variant?: "pri" | "ghost" | "danger" } {
  const v = REF_VARIANT[variant];
  return v ? { variant: v } : {};
}

// The settings views' button API on the reference's .btn, so each call site keeps its props.
export function Button({ variant = "secondary", size: _size, busy = false, icon, disabled, children, ...rest }: Props) {
  return (
    <RefButton {...rest} {...variantProp(variant)} sm disabled={disabled || busy} aria-busy={busy ? "true" : undefined}>
      {busy ? <span class="spin" style={{ width: "14px", height: "14px" }} /> : icon}
      {children}
    </RefButton>
  );
}
