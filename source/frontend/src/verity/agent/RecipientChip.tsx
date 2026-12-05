import { useEffect, useRef, useState } from "preact/hooks";
import { desktopAPI, type ContactView } from "../../bridge/api";
import { shortAddress } from "../../lib/format";
import { ContactAvatar } from "../ContactAvatar";
import { Popover } from "../Popover";

// Selects a saved recipient by replacing only the destination in a transfer prompt.
export function RecipientChip({ text, onChange }: { text: string; onChange: (text: string) => void }) {
  const [contacts, setContacts] = useState<ContactView[]>([]);
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const [error, setError] = useState(false);
  const button = useRef<HTMLButtonElement>(null);
  const match = /\b(?:send|pay|transfer)\b[^\n]*?\bto\s*(.*?)(?=\s+(?:for|with|on)\b|$)/i.exec(text);
  const recipient = match?.[1]?.trim() ?? "";
  const contact = contacts.find((c) => [c.address, c.label, c.ens ?? ""].some((v) => v.toLowerCase() === recipient.toLowerCase()));
  useEffect(() => {
    if (!match) return;
    let live = true;
    desktopAPI.listContacts().then((r) => { if (live) { setContacts(r.contacts); setError(false); } }, () => { if (live) setError(true); });
    return () => { live = false; };
  }, [!!match, open]);
  if (!match) return null;
  return <>
    <button type="button" class="cb bord tochip" ref={button} aria-label="Select recipient" aria-haspopup="dialog" aria-expanded={open} onClick={() => { setQuery(""); setOpen(!open); }}>
      <span class="tc-l">To</span>{contact && <ContactAvatar name={contact.label} cls="sm" />}<b>{contact?.label || (recipient ? shortAddress(recipient) : "Choose contact")}</b><span aria-hidden="true">⌄</span>
    </button>
    <Popover anchor={button.current} open={open} onClose={() => setOpen(false)} place="above">
      <div class="recipient-picker" role="dialog" aria-label="Choose recipient">
        <input aria-label="Search contacts" placeholder="Search contacts" value={query} onInput={(e) => setQuery(e.currentTarget.value)} />
        {contacts.filter((c) => `${c.label} ${c.address}`.toLowerCase().includes(query.toLowerCase())).map((c) => <button type="button" class="pi" key={c.id} onClick={() => {
          const start = match.index + match[0].length - (match[1]?.length ?? 0);
          onChange(text.slice(0, start) + c.address + text.slice(start + (match[1]?.length ?? 0)));
          setOpen(false);
        }}><ContactAvatar name={c.label} cls="sm" /><span>{c.label}<small>{shortAddress(c.address)}</small></span></button>)}
        {error ? <p role="alert">Could not load contacts. Reopen to retry.</p> : !contacts.length && <p>No saved contacts. Add one in Contacts, or type an address in your message.</p>}
      </div>
    </Popover>
  </>;
}
