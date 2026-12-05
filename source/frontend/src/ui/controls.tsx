import type { ComponentChildren, JSX, Ref } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";
import { writeClipboard } from "../lib/clipboard";
import { IconCheck, IconChevronRight, IconCopy, IconInfo } from "./icons";

type ButtonVariant = "primary" | "secondary" | "quiet" | "destructive" | "destructive-quiet";
type ButtonSize = "sm" | "md" | "lg";

interface ButtonProps extends Omit<JSX.ButtonHTMLAttributes<HTMLButtonElement>, "size" | "loading"> {
  variant?: ButtonVariant;
  size?: ButtonSize;
  busy?: boolean;
  icon?: ComponentChildren;
  buttonRef?: Ref<HTMLButtonElement>;
  disabled?: boolean;
}

export function Button(props: ButtonProps) {
  const {
    variant = "secondary",
    size = "md",
    busy = false,
    icon,
    children,
    class: cls,
    buttonRef,
    disabled,
    ...rest
  } = props;
  const classes = ["btn", `btn-${variant}`, `btn-${size}`, busy ? "is-busy" : "", cls ?? ""]
    .filter(Boolean)
    .join(" ");
  return (
    <button
      type="button"
      {...rest}
      ref={buttonRef ?? null}
      class={classes}
      disabled={disabled || busy}
      aria-busy={busy ? "true" : undefined}
    >
      {busy ? <Spinner size={12} /> : icon}
      {children !== undefined && <span class="btn-label">{children}</span>}
    </button>
  );
}

interface IconButtonProps extends Omit<JSX.HTMLAttributes<HTMLButtonElement>, "label"> {
  label: string;
  children: ComponentChildren;
  disabled?: boolean;
}

export function IconButton({ label, children, class: cls, ...rest }: IconButtonProps) {
  return (
    <button
      type="button"
      {...rest}
      class={`icon-btn${cls ? ` ${cls}` : ""}`}
      aria-label={label}
      title={label}
    >
      {children}
    </button>
  );
}

export function Spinner({ size = 14, label }: { size?: number; label?: string }) {
  return (
    <span
      class="spinner"
      role={label ? "status" : undefined}
      aria-label={label}
      aria-hidden={label ? undefined : "true"}
    >
      <svg width={size} height={size} viewBox="0 0 16 16" fill="none">
        <circle cx="8" cy="8" r="6" stroke="currentColor" stroke-opacity="0.25" stroke-width="2" />
        <path d="M14 8a6 6 0 0 0-6-6" stroke="currentColor" stroke-width="2" stroke-linecap="round" />
      </svg>
    </span>
  );
}

export function Skeleton({ width, lines = 1 }: { width?: "short" | "medium" | "long"; lines?: number }) {
  return (
    <span class="skeleton-group" aria-hidden="true">
      {Array.from({ length: lines }, (_, i) => (
        <span
          key={i}
          class={`skeleton skeleton-${i === lines - 1 && lines > 1 ? "short" : width ?? "long"}`}
        />
      ))}
    </span>
  );
}

type BadgeTone = "neutral" | "accent" | "local" | "hosted" | "warning" | "danger" | "success";

export function Badge({
  tone = "neutral",
  children,
  title,
}: {
  tone?: BadgeTone;
  children: ComponentChildren;
  title?: string;
}) {
  return (
    <span class={`badge badge-${tone}`} title={title}>
      {children}
    </span>
  );
}

let fieldSeq = 0;
export function useFieldId(prefix: string): string {
  const ref = useRef<string>("");
  if (!ref.current) {
    fieldSeq += 1;
    ref.current = `${prefix}-${fieldSeq}`;
  }
  return ref.current;
}

/** useInfo returns an "About" button for a field and the explanation it
 * shows. Every settings field carries one, so a user who is not a developer
 * can learn what a field is for, whether it is optional, and what to enter.
 * Ported from PR #10. */
export function useInfo(label: string, info: ComponentChildren | undefined) {
  const [open, setOpen] = useState(false);
  const id = useFieldId("info");
  // Esc closes an open explanation wherever focus is. WebKit does not focus
  // a button on a mouse click, so a key handler on the button alone never
  // sees Esc after the button was clicked.
  useEffect(() => {
    if (!open) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") setOpen(false);
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [open]);
  if (!info) return { button: null, panel: null };
  const button = (
    <button
      type="button"
      class={`info-btn${open ? " is-open" : ""}`}
      aria-label={`About ${label}`}
      aria-expanded={open ? "true" : "false"}
      aria-controls={id}
      title={`About ${label}`}
      onClick={() => setOpen(!open)}
      onKeyDown={(e) => {
        if (e.key === "Escape" && open) {
          e.stopPropagation();
          setOpen(false);
        }
      }}
    >
      <IconInfo size={13} />
    </button>
  );
  const panel = open ? (
    <div class="info-panel" id={id} role="note">
      {info}
    </div>
  ) : null;
  return { button, panel };
}

/** InfoTip is the info button and its explanation for a control that is
 * not one of the field components, such as a secure-prompt row. It is a
 * block; inside a heading or label, use useInfo and place the panel after. */
export function InfoTip({ label, children }: { label: string; children: ComponentChildren }) {
  const { button, panel } = useInfo(label, children);
  return (
    <div class="info-tip">
      {button}
      {panel}
    </div>
  );
}

/** A page title with an info button, in place of a line of text under it. */
export function TitleInfo({ title, children }: { title: string; children: ComponentChildren }) {
  const { button, panel } = useInfo(title.toLowerCase(), children);
  return (
    <>
      <h1 class="ph1">{title} {button}</h1>
      {panel}
    </>
  );
}

interface FieldShellProps {
  id: string;
  label: string;
  help?: ComponentChildren;
  info?: ComponentChildren;
  error?: string | null;
  children: ComponentChildren;
  trailing?: ComponentChildren;
  hideLabel?: boolean;
}

function FieldShell({ id, label, help, info, error, children, trailing, hideLabel }: FieldShellProps) {
  const about = useInfo(label, info);
  return (
    <div class={`field${error ? " has-error" : ""}`}>
      <div class={`field-label-row${hideLabel ? " visually-hidden" : ""}`}>
        <span class="field-label-group">
          <label class="field-label" for={id}>
            {label}
          </label>
          {about.button}
        </span>
        {trailing}
      </div>
      {about.panel}
      {children}
      {error ? (
        <p class="field-error" id={`${id}-error`}>
          {error}
        </p>
      ) : help ? (
        <p class="field-help" id={`${id}-help`}>
          {help}
        </p>
      ) : null}
    </div>
  );
}

interface TextFieldProps {
  label: string;
  value: string;
  onInput: (value: string) => void;
  placeholder?: string;
  help?: ComponentChildren;
  /** What the field is for, shown by its info button. */
  info?: ComponentChildren;
  error?: string | null;
  mono?: boolean;
  disabled?: boolean;
  readOnly?: boolean;
  autoFocus?: boolean;
  maxLength?: number;
  trailing?: ComponentChildren;
  hideLabel?: boolean;
  list?: string;
  onKeyDown?: (e: KeyboardEvent) => void;
  inputRef?: Ref<HTMLInputElement>;
}

export function TextField(p: TextFieldProps) {
  const id = useFieldId("tf");
  const localRef = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (p.autoFocus) {
      localRef.current?.focus();
    }
  }, [p.autoFocus]);
  const describedBy = p.error ? `${id}-error` : p.help ? `${id}-help` : undefined;
  return (
    <FieldShell
      id={id}
      label={p.label}
      help={p.help}
      info={p.info}
      error={p.error ?? null}
      trailing={p.trailing}
      hideLabel={p.hideLabel ?? false}
    >
      <input
        ref={(el) => {
          localRef.current = el;
          if (typeof p.inputRef === "function") {
            p.inputRef(el);
          } else if (p.inputRef) {
            p.inputRef.current = el;
          }
        }}
        id={id}
        class={`input${p.mono ? " mono" : ""}`}
        type="text"
        value={p.value}
        placeholder={p.placeholder}
        disabled={p.disabled}
        readOnly={p.readOnly}
        maxLength={p.maxLength}
        list={p.list}
        spellcheck={false}
        autocomplete="off"
        autocapitalize="off"
        aria-invalid={p.error ? "true" : undefined}
        aria-describedby={describedBy}
        onInput={(e) => p.onInput((e.currentTarget as HTMLInputElement).value)}
        onKeyDown={p.onKeyDown}
      />
    </FieldShell>
  );
}

interface SelectFieldProps {
  label: string;
  value: string;
  options: ReadonlyArray<{ value: string; label: string }>;
  onChange: (value: string) => void;
  help?: ComponentChildren;
  info?: ComponentChildren;
  error?: string | null;
  disabled?: boolean;
}

export function SelectField(p: SelectFieldProps) {
  const id = useFieldId("sf");
  return (
    <FieldShell id={id} label={p.label} help={p.help} info={p.info} error={p.error ?? null}>
      <div class="select-wrap">
        <select
          id={id}
          class="input select"
          value={p.value}
          disabled={p.disabled}
          aria-describedby={p.error ? `${id}-error` : p.help ? `${id}-help` : undefined}
          onChange={(e) => p.onChange((e.currentTarget as HTMLSelectElement).value)}
        >
          {p.options.map((o) => (
            <option key={o.value} value={o.value}>
              {o.label}
            </option>
          ))}
        </select>
        <svg class="select-chevron" width="10" height="10" viewBox="0 0 10 10" aria-hidden="true">
          <path d="M2 3.5 5 6.5 8 3.5" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round" />
        </svg>
      </div>
    </FieldShell>
  );
}

interface ToggleProps {
  label: string;
  checked: boolean;
  onChange: (checked: boolean) => void;
  description?: ComponentChildren;
  info?: ComponentChildren;
  disabled?: boolean;
}

export function Toggle(p: ToggleProps) {
  const id = useFieldId("tg");
  const about = useInfo(p.label, p.info);
  return (
    <div class="toggle-row">
      <div class="toggle-text">
        <span class="field-label-group">
          <label class="toggle-label" for={id}>
            {p.label}
          </label>
          {about.button}
        </span>
        {about.panel}
        {p.description && (
          <p class="field-help" id={`${id}-desc`}>
            {p.description}
          </p>
        )}
      </div>
      <button
        id={id}
        type="button"
        role="switch"
        class="switch"
        aria-checked={p.checked ? "true" : "false"}
        aria-describedby={p.description ? `${id}-desc` : undefined}
        disabled={p.disabled}
        onClick={() => p.onChange(!p.checked)}
      >
        <span class="switch-thumb" />
      </button>
    </div>
  );
}

export function Checkbox(p: {
  label: string;
  checked: boolean;
  onChange: (checked: boolean) => void;
  description?: string;
  info?: ComponentChildren;
  disabled?: boolean;
}) {
  const id = useFieldId("cb");
  const about = useInfo(p.label, p.info);
  return (
    <div class="checkbox-row">
      <input
        id={id}
        type="checkbox"
        class="checkbox"
        checked={p.checked}
        disabled={p.disabled}
        onChange={(e) => p.onChange((e.currentTarget as HTMLInputElement).checked)}
      />
      <div>
        <span class="field-label-group">
          <label for={id} class="checkbox-label">
            {p.label}
          </label>
          {about.button}
        </span>
        {about.panel}
        {p.description && <p class="field-help">{p.description}</p>}
      </div>
    </div>
  );
}

export function CopyButton({
  text,
  label = "Copy",
  size = "sm",
  class: cls,
  iconOnly = false,
}: {
  text: string;
  label?: string;
  size?: ButtonSize;
  class?: string;
  /** Show only the icon; label becomes the accessible name. */
  iconOnly?: boolean;
}) {
  const [copied, setCopied] = useState(false);
  const timerRef = useRef<number | null>(null);

  useEffect(() => {
    return () => {
      if (timerRef.current !== null) {
        window.clearTimeout(timerRef.current);
      }
    };
  }, []);

  async function handleCopy() {
    try {
      await writeClipboard(text);
      setCopied(true);
      if (timerRef.current !== null) {
        window.clearTimeout(timerRef.current);
      }
      timerRef.current = window.setTimeout(() => {
        setCopied(false);
        timerRef.current = null;
      }, 2000);
    } catch {
      // Fallback ignore
    }
  }

  return (
    <Button
      size={size}
      variant={copied ? "primary" : "secondary"}
      onClick={handleCopy}
      icon={copied ? <IconCheck size={12} /> : <IconCopy size={12} />}
      class={cls}
      title={iconOnly ? (copied ? "Copied" : label) : "Copy to clipboard"}
      {...(iconOnly ? { "aria-label": copied ? "Copied" : label } : {})}
    >
      {iconOnly ? null : copied ? "Copied" : label}
    </Button>
  );
}

/** One copyable Terminal command, with an optional caption above it. */
export function CommandLine({ command, label }: { command: string; label?: string }) {
  return (
    <div class="cmd-line-wrap">
      {label && <div class="cmd-line-label">{label}</div>}
      <div class="cmd-line">
        <pre class="cmd-code">
          <span class="cmd-prompt" aria-hidden="true">$ </span>
          {command}
        </pre>
        <CopyButton text={command} size="sm" iconOnly label="Copy command" class="cmd-copy" />
      </div>
    </div>
  );
}

/** A labelled value with a copy icon, for values the user types into another app. */
export function CopyField({ label, value }: { label: string; value: string }) {
  return (
    <div class="copy-field">
      <span class="copy-field-label">{label}</span>
      <div class="cmd-line">
        <pre class="cmd-code">{value}</pre>
        <CopyButton text={value} size="sm" iconOnly label={`Copy ${label.toLowerCase()}`} class="cmd-copy" />
      </div>
    </div>
  );
}

/**
 * One numbered setup step: a title, a short explanation, then its command (if any) and any
 * alternative commands passed as children.
 */
export function CommandSnippet({
  command,
  description,
  label,
  step,
  children,
}: {
  command?: string;
  description?: string;
  label?: string;
  step?: number;
  children?: ComponentChildren;
}) {
  return (
    <div class="cmd-snippet">
      {step !== undefined && <span class="cmd-step" aria-hidden="true">{step}</span>}
      <div class="cmd-snippet-main">
        {label && <div class="cmd-snippet-label">{label}</div>}
        {description && <div class="cmd-snippet-desc">{description}</div>}
        {command && <CommandLine command={command} />}
        {children}
      </div>
    </div>
  );
}

/**
 * A collapsed help section, closed by default, that reveals setup commands and notes
 * where a setting needs them. Built on <details>/<summary>, so keyboard and screen
 * reader support come from the platform.
 */
export function HelpToggle({
  label,
  hint,
  children,
  defaultOpen = false,
}: {
  label: string;
  hint?: string;
  children: ComponentChildren;
  defaultOpen?: boolean;
}) {
  return (
    <details class="help-toggle" open={defaultOpen}>
      <summary class="help-toggle-summary">
        <span class="help-toggle-text">
          <span class="help-toggle-label">{label}</span>
          {hint && <span class="help-toggle-hint">{hint}</span>}
        </span>
        <IconChevronRight size={14} class="help-toggle-chevron" />
      </summary>
      <div class="help-toggle-body">{children}</div>
    </details>
  );
}
