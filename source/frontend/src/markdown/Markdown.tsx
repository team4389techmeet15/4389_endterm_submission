import type { ComponentChildren, VNode } from "preact";
import { useMemo, useState } from "preact/hooks";
import { marked, type Token, type Tokens } from "marked";
import { decodeHTML } from "entities";
import { desktopAPI } from "../bridge/api";
import { describeThrown } from "../lib/errors";
import { toast } from "../state/app";

// DA-04: model output is rendered from lexer tokens into a fixed set of Preact elements.
// Raw HTML and unknown tokens become literal text, images become text, links become buttons
// that ask Go to validate and confirm the URL natively. Nothing here sets HTML.

function imageHost(href: string): string {
  try {
    return new URL(href).host || "no host";
  } catch {
    return "invalid address";
  }
}

function LinkButton({ href, children }: { href: string; children: ComponentChildren }) {
  const [pending, setPending] = useState(false);
  async function open(): Promise<void> {
    if (pending) {
      return;
    }
    setPending(true);
    try {
      const res = await desktopAPI.openExternalLink({ url: href });
      if (!res.opened) {
        toast("Link not opened.");
      }
    } catch (err) {
      const copy = describeThrown(err);
      toast(copy.detail ? `${copy.title} ${copy.detail}` : copy.title, "error");
    } finally {
      setPending(false);
    }
  }
  return (
    <button
      type="button"
      class={`md-link${pending ? " is-pending" : ""}`}
      title={pending ? "Waiting for confirmation in the system dialog" : href}
      aria-busy={pending ? "true" : undefined}
      onClick={() => void open()}
    >
      {children}
    </button>
  );
}

function literal(raw: string, key: number | string): VNode {
  return (
    <span key={key} class="md-literal">
      {raw}
    </span>
  );
}

function renderInline(tokens: Token[] | undefined, inLink = false): ComponentChildren[] {
  if (!tokens) {
    return [];
  }
  return tokens.map((t, i) => {
    const tok = t as Tokens.Generic;
    switch (tok.type) {
      case "text": {
        const tt = t as Tokens.Text;
        if (tt.tokens && tt.tokens.length > 0) {
          return <span key={i}>{renderInline(tt.tokens, inLink)}</span>;
        }
        return decodeHTML(tt.text);
      }
      case "escape":
        return (t as Tokens.Escape).text;
      case "strong":
        return <strong key={i}>{renderInline((t as Tokens.Strong).tokens, inLink)}</strong>;
      case "em":
        return <em key={i}>{renderInline((t as Tokens.Em).tokens, inLink)}</em>;
      case "del":
        return <del key={i}>{renderInline((t as Tokens.Del).tokens, inLink)}</del>;
      case "codespan":
        return (
          <code key={i} class="md-code-inline">
            {(t as Tokens.Codespan).text}
          </code>
        );
      case "br":
        return <br key={i} />;
      case "link": {
        const link = t as Tokens.Link;
        // OpenExternalLink accepts only https, so any other link would be a button that always
        // fails. Show it as text with its target instead.
        if (!/^https:\/\//i.test(link.href)) {
          return (
            <span key={i}>
              {renderInline(link.tokens, true)}
              {link.text !== link.href && ` (${link.href})`}
            </span>
          );
        }
        if (inLink) {
          return <span key={i}>{renderInline(link.tokens, true)}</span>;
        }
        return (
          <LinkButton key={i} href={link.href}>
            {renderInline(link.tokens, true)}
          </LinkButton>
        );
      }
      case "image": {
        const img = t as Tokens.Image;
        const alt = decodeHTML(img.text || "untitled");
        return (
          <span key={i} class="md-image-text">
            {`[image: ${alt} (${imageHost(img.href)})]`}
          </span>
        );
      }
      case "checkbox":
        return (
          <span key={i} class="md-task" aria-label={(t as Tokens.Checkbox).checked ? "Done" : "Not done"}>
            {(t as Tokens.Checkbox).checked ? "[x] " : "[ ] "}
          </span>
        );
      case "html":
        return literal(tok.raw, i);
      default:
        return literal(tok.raw, i);
    }
  });
}

function Caret() {
  return <span class="caret" aria-hidden="true" />;
}

function renderListItem(item: Tokens.ListItem, key: number, caret = false): VNode {
  const children: ComponentChildren[] = [];
  item.tokens.forEach((t, i) => {
    if (t.type === "text") {
      const tt = t as Tokens.Text;
      children.push(
        <span key={i}>{tt.tokens && tt.tokens.length > 0 ? renderInline(tt.tokens) : decodeHTML(tt.text)}</span>
      );
    } else if (t.type === "checkbox") {
      children.push(renderInline([t])[0]);
    } else {
      children.push(...renderBlocks([t], caret && i === item.tokens.length - 1, `${key}-${i}`));
    }
  });
  const lastIsBlock = item.tokens.length > 0 && item.tokens[item.tokens.length - 1]?.type !== "text";
  if (caret && !lastIsBlock) {
    children.push(<Caret key="caret" />);
  }
  return (
    <li key={key} class={item.task ? "md-task-item" : undefined}>
      {children}
    </li>
  );
}

function alignClass(a: "center" | "left" | "right" | null): string | undefined {
  return a ? `align-${a}` : undefined;
}

function renderBlocks(tokens: Token[], caret: boolean, keyPrefix = "b"): VNode[] {
  const out: VNode[] = [];
  const visible = tokens.filter((t) => t.type !== "space" && t.type !== "def");
  visible.forEach((t, i) => {
    const key = `${keyPrefix}-${i}`;
    const last = caret && i === visible.length - 1;
    const tok = t as Tokens.Generic;
    switch (tok.type) {
      case "paragraph":
        out.push(
          <p key={key}>
            {renderInline((t as Tokens.Paragraph).tokens)}
            {last && <Caret />}
          </p>
        );
        return;
      case "heading": {
        const h = t as Tokens.Heading;
        const depth = Math.min(6, Math.max(1, h.depth));
        const content = renderInline(h.tokens);
        const node =
          depth === 1 ? <h1 key={key}>{content}</h1>
          : depth === 2 ? <h2 key={key}>{content}</h2>
          : depth === 3 ? <h3 key={key}>{content}</h3>
          : depth === 4 ? <h4 key={key}>{content}</h4>
          : depth === 5 ? <h5 key={key}>{content}</h5>
          : <h6 key={key}>{content}</h6>;
        out.push(node);
        break;
      }
      case "code": {
        const c = t as Tokens.Code;
        out.push(
          <div key={key} class="md-code-block">
            {c.lang && <div class="md-code-lang">{c.lang.split(/\s/)[0]}</div>}
            <pre>
              <code>{c.text}</code>
            </pre>
          </div>
        );
        break;
      }
      case "blockquote":
        out.push(
          <blockquote key={key}>{renderBlocks((t as Tokens.Blockquote).tokens, last, key)}</blockquote>
        );
        return;
      case "hr":
        out.push(<hr key={key} />);
        break;
      case "list": {
        const l = t as Tokens.List;
        const items = l.items.map((item, j) => renderListItem(item, j, last && j === l.items.length - 1));
        out.push(
          l.ordered ? (
            <ol key={key} start={typeof l.start === "number" && l.start !== 1 ? l.start : undefined}>
              {items}
            </ol>
          ) : (
            <ul key={key}>{items}</ul>
          )
        );
        return;
      }
      case "table": {
        const tb = t as Tokens.Table;
        out.push(
          <div key={key} class="md-table-wrap">
            <table>
              <thead>
                <tr>
                  {tb.header.map((cell, j) => (
                    <th key={j} class={alignClass(cell.align)}>
                      {renderInline(cell.tokens)}
                    </th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {tb.rows.map((row, r) => (
                  <tr key={r}>
                    {row.map((cell, j) => (
                      <td key={j} class={alignClass(cell.align)}>
                        {renderInline(cell.tokens)}
                      </td>
                    ))}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        );
        break;
      }
      case "text": {
        const tt = t as Tokens.Text;
        out.push(
          <p key={key}>
            {tt.tokens && tt.tokens.length > 0 ? renderInline(tt.tokens) : decodeHTML(tt.text)}
            {last && <Caret />}
          </p>
        );
        return;
      }
      case "html":
        out.push(
          <p key={key} class="md-literal-block">
            {tok.raw}
          </p>
        );
        break;
      default:
        out.push(
          <p key={key} class="md-literal-block">
            {tok.raw}
          </p>
        );
    }
    if (last) {
      out.push(<Caret key={`${key}-caret`} />);
    }
  });
  if (caret && visible.length === 0) {
    out.push(<Caret key="caret-only" />);
  }
  return out;
}

export function Markdown({ text, streaming = false }: { text: string; streaming?: boolean }) {
  const tokens = useMemo(() => marked.lexer(text, { gfm: true }), [text]);
  return <div class="md">{renderBlocks(tokens, streaming)}</div>;
}
