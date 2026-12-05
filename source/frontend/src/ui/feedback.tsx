import type { ComponentChildren } from "preact";
import { useEffect, useRef } from "preact/hooks";
import { Button, Spinner } from "./controls";
import { IconCheck, IconError, IconInfo, IconWarning } from "./icons";

type BannerTone = "info" | "warning" | "error";

export function Banner({
  tone,
  title,
  children,
  actions,
  icon,
  live,
}: {
  tone: BannerTone;
  title: ComponentChildren;
  children?: ComponentChildren;
  actions?: ComponentChildren;
  icon?: ComponentChildren;
  live?: boolean;
}) {
  const glyph =
    icon ?? (tone === "info" ? <IconInfo /> : tone === "warning" ? <IconWarning /> : <IconError />);
  return (
    <div
      class={`banner banner-${tone}`}
      role={live ? (tone === "error" ? "alert" : "status") : undefined}
    >
      <span class="banner-icon">{glyph}</span>
      <div class="banner-body">
        <p class="banner-title">{title}</p>
        {children && <div class="banner-text">{children}</div>}
      </div>
      {actions && <div class="banner-actions">{actions}</div>}
    </div>
  );
}

// Inline replacement for window.confirm, which the shell blocks. Cancel takes focus first,
// matching the native dialogs where Cancel is the default.
export function InlineConfirm({
  message,
  detail,
  confirmLabel,
  onConfirm,
  onCancel,
  destructive = false,
  busy = false,
  compact = false,
}: {
  message: string;
  detail?: string;
  confirmLabel: string;
  onConfirm: () => void;
  onCancel: () => void;
  destructive?: boolean;
  busy?: boolean;
  compact?: boolean;
}) {
  const cancelRef = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    cancelRef.current?.focus();
  }, []);
  return (
    <div
      class={`inline-confirm${compact ? " is-compact" : ""}${destructive ? " is-destructive" : ""}`}
      role="group"
      aria-label={message}
      onKeyDown={(e) => {
        if (e.key === "Escape") {
          e.preventDefault();
          e.stopPropagation();
          onCancel();
        }
      }}
    >
      <div class="inline-confirm-text">
        <p class="inline-confirm-message">{message}</p>
        {detail && <p class="inline-confirm-detail">{detail}</p>}
      </div>
      <div class="inline-confirm-actions">
        <Button size="sm" variant="secondary" buttonRef={cancelRef} onClick={onCancel} disabled={busy}>
          Cancel
        </Button>
        <Button
          size="sm"
          variant={destructive ? "destructive" : "primary"}
          onClick={onConfirm}
          busy={busy}
        >
          {confirmLabel}
        </Button>
      </div>
    </div>
  );
}

// Shown while Go holds a call open behind a native NSAlert. The dialog itself is outside the WebView.
export function StatusLine({ tone, children }: { tone: "ok" | "warn"; children: ComponentChildren }) {
  return (
    <p class={`status-line is-${tone}`} role="status">
      {tone === "ok" ? <IconCheck size={12} /> : <IconWarning size={12} />}
      <span>{children}</span>
    </p>
  );
}

export function PendingNote({ children }: { children?: ComponentChildren }) {
  return (
    <p class="pending-note" role="status">
      <Spinner size={12} />
      <span>{children ?? "Waiting for confirmation in the system dialog"}</span>
    </p>
  );
}

export function EmptyState({
  icon,
  title,
  children,
  actions,
}: {
  icon?: ComponentChildren;
  title: string;
  children?: ComponentChildren;
  actions?: ComponentChildren;
}) {
  return (
    <div class="empty-state">
      {icon && <div class="empty-icon">{icon}</div>}
      <h2 class="empty-title">{title}</h2>
      {children && <div class="empty-text">{children}</div>}
      {actions && <div class="empty-actions">{actions}</div>}
    </div>
  );
}

export function Kbd({ children }: { children: ComponentChildren }) {
  return <kbd class="kbd">{children}</kbd>;
}
