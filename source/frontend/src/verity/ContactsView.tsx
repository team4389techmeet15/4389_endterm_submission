import { TitleInfo } from "../ui/controls";
import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import { desktopAPI, subscribeAppNotices, type ActivityUSDQuote, type ContactView, type GetMemoryResponse, type GrantView, type WatchActivityRow } from "../bridge/api";
import { describeThrown, errorCode, errorMessage } from "../lib/errors";
import { short } from "../lib/format";
import { writeClipboard } from "../lib/clipboard";
import { useStore } from "../lib/store";
import { draftInNewChat, navigate, store, toast } from "../state/app";
import { InlineConfirm } from "../ui/feedback";
import { Button } from "./Button";
import { ContactAvatar } from "./ContactAvatar";
import { ContactTransaction } from "./ContactTransaction";
import { contactActivity, contactAgo, contactTotal, contactUSD, type ContactActivityRow } from "./contactActivity";
import { copyText } from "./copy";
import { Countdown, grantPill, grantTypeLabel } from "./GrantCards";
import { requestGrantDraft } from "./GrantsView";
import { grantUsageProgress } from "../lib/grantUsage";
import { ICopy, IPlus, ISend } from "./icons";
import { Popover } from "./Popover";
import { Table } from "./Table";
import { TokBadge } from "./overview/TokBadge";

type Mode = "view" | "new" | "edit";
const ADDRESS = /^0x[0-9a-fA-F]{40}$/;
const firstName = (c: ContactView) => c.label.split(/\s+/)[0] ?? c.label;
const IStar = ({ on = false }: { on?: boolean }) => <svg class="i" viewBox="0 0 16 16" style={{ width: "15px", height: "15px", ...(on ? { fill: "var(--warn)", stroke: "var(--warn)" } : {}) }} aria-hidden="true"><path d="m8 1.8 1.9 3.9 4.3.6-3.1 3 .7 4.3L8 11.6l-3.8 2 .7-4.3-3.1-3 4.3-.6Z" /></svg>;
const IEdit = () => <svg class="i" viewBox="0 0 16 16" style={{ width: "15px", height: "15px" }} aria-hidden="true"><path d="M10.5 2.8 13.2 5.5 6 12.7l-3.2.5.5-3.2z" /></svg>;
const IShare = () => <svg class="i" viewBox="0 0 16 16" style={{ width: "15px", height: "15px" }} aria-hidden="true"><path d="M8 10V2.5M5 5.5 8 2.5l3 3M3 9v4h10V9" /></svg>;
const IRequest = () => <svg class="i" viewBox="0 0 16 16" style={{ width: "15px", height: "15px" }} aria-hidden="true"><path d="M8 3v10M4 9l4 4 4-4" /></svg>;

// Keeps contact activity scoped to the wallet and network currently on screen.
function useContactData() {
  const wallet = useStore(store, (s) => s.wallet?.address);
  const chainId = useStore(store, (s) => s.settings?.rpcs.find((r) => r.isActive)?.chainId);
  const [contacts, setContacts] = useState<ContactView[]>([]);
  const [memory, setMemory] = useState<GetMemoryResponse | null>(null);
  const [grants, setGrants] = useState<GrantView[]>([]);
  const [usdQuote, setUSDQuote] = useState<ActivityUSDQuote | null>(null);
  const [activity, setActivity] = useState<WatchActivityRow[]>([]);
  const [loadError, setLoadError] = useState("");
  const [ready, setReady] = useState(false);
  const [revision, setRevision] = useState(0);
  useEffect(() => subscribeAppNotices((notice) => {
    if (["payment.receipt", "grant.payment", "watch.updated", "watch.activity", "wallet.updated"].includes(notice.kind)) setRevision((r) => r + 1);
  }), []);
  useEffect(() => {
    let live = true;
    setMemory(null); setGrants([]); setActivity([]); setUSDQuote(null); setLoadError("");
    desktopAPI.listContacts().then((r) => live && setContacts(r.contacts)).catch((err: unknown) => live && setLoadError(describeThrown(err).title)).finally(() => live && setReady(true));
    desktopAPI.getMemory().then((r) => live && setMemory(r)).catch(() => undefined);
    desktopAPI.listGrants().then((r) => live && setGrants(r.grants.filter((g) => g.chainId === chainId))).catch(() => undefined);
    const loadActivity = () => desktopAPI.listWatchActivity(500, true).then((r) => { if (live) { setActivity(r.activity.filter((row) => row.chainId === chainId)); setUSDQuote(r.usdQuote && r.usdQuote.chainId === chainId ? r.usdQuote : null); } }).catch(() => { if (live) setUSDQuote(null); });
    void loadActivity();
    const refresh = window.setInterval(() => void loadActivity(), 60_000);
    return () => { live = false; window.clearInterval(refresh); };
  }, [wallet, chainId, revision]);
  return { contacts, setContacts, memory, setMemory, grants, activity, usdQuote, chainId, loadError, ready };
}
type ContactData = ReturnType<typeof useContactData>;

function ContactList({ data, query, selected, mode, onSelect }: { data: ContactData; query: string; selected: string | null; mode: Mode; onSelect: (id: string) => void }) {
  const q = query.toLowerCase();
  const shown = data.contacts.filter((c) => `${c.label} ${c.address} ${c.ens ?? ""} ${c.note ?? ""}`.toLowerCase().includes(q)).sort((a, b) => a.label.localeCompare(b.label));
  const favourites = shown.filter((c) => c.favourite), rest = shown.filter((c) => !c.favourite);
  const item = (c: ContactView) => {
    const last = contactActivity(c, data.activity, data.memory, data.chainId)[0];
    return <button key={c.id} type="button" class={`ct-i ${c.id === selected && mode !== "new" ? "on" : ""}`} data-ksel={c.id} onClick={() => onSelect(c.id)}>
      <ContactAvatar name={c.label} /><span class="t"><b>{c.label}</b><small>{c.ens || short(c.address)}</small></span>
      <span class="r"><small>{last ? contactAgo(last.time) : "No payments"}</small></span>
    </button>;
  };
  return <>{!shown.length && <div class="ct-empty">{query ? <>No contacts match “{query}”.</> : "No contacts yet."}</div>}
    {!!favourites.length && <><div class="ct-g">Favourites</div>{favourites.map(item)}</>}
    {!!rest.length && <><div class="ct-g">{favourites.length ? "Everyone else" : "Contacts"}</div>{rest.map(item)}</>}
  </>;
}

function ContactForm({ contact, busy, error, addressInvalid, memory, onEdit, onCancel, onSave, onDelete, onAsset }: {
  contact: ContactView | undefined; busy: boolean; error: string; addressInvalid: boolean; memory: GetMemoryResponse | null;
  onEdit: () => void; onCancel: () => void; onSave: (name: string, address: string, note: string) => void; onDelete: () => void; onAsset: (asset: string) => void;
}) {
  const [name, setName] = useState(contact?.label ?? "");
  const [address, setAddress] = useState(contact?.ens || contact?.address || "");
  const [note, setNote] = useState(contact?.note ?? "");
  const nameRef = useRef<HTMLInputElement>(null);
  useEffect(() => { nameRef.current?.focus(); }, []);
  return <div class="cp-form">
    <div class="ct-g" style={{ padding: "0 0 14px" }}>{contact ? "Edit contact" : "New contact"}</div>
    <div class="fgrid"><div class="fi"><label for="kN">Name</label><input id="kN" ref={nameRef} value={name} maxLength={128} placeholder="e.g. Alex" onInput={(e) => { setName(e.currentTarget.value); onEdit(); }} /></div>
      <div class="fi mono"><label for="kA">Address or ENS</label><input id="kA" value={address} placeholder="0x… or name.eth" spellcheck={false} aria-invalid={addressInvalid || undefined} onInput={(e) => { setAddress(e.currentTarget.value); onEdit(); }} /></div></div>
    <div class="fi" style={{ marginTop: "12px" }}><label for="kNote">Note</label><input id="kNote" value={note} maxLength={1000} placeholder="What you usually pay them for" onInput={(e) => setNote(e.currentTarget.value)} /></div>
    {error && <div class="gerr" role="alert">{error}</div>}
    <div class="cp-fa">{contact && <Button sm variant="danger" disabled={busy} onClick={onDelete}>Delete contact</Button>}<span style={{ flex: 1 }} />
      <Button variant="ghost" disabled={busy} onClick={onCancel}>Cancel</Button><Button variant="pri" disabled={busy} data-ksave onClick={() => onSave(name, address, note)}>{busy ? "Waiting for you…" : contact ? "Save changes" : "Add contact"}</Button></div>
    {contact && memory && <div class="cp-sec"><div class="fi" style={{ maxWidth: "260px" }}><label for="kAsset">Payment asset</label><select id="kAsset" value={memory.contactAssets?.[contact.id] ?? ""} onChange={(e) => onAsset(e.currentTarget.value)}><option value="">No preference</option>{memory.assetChoices.map((asset) => <option key={asset}>{asset}</option>)}</select></div></div>}
  </div>;
}

function ContactGrantRow({ g }: { g: GrantView }) {
  const [pill, label] = grantPill(g), usage = grantUsageProgress(g.usage);
  const hours = g.periodSeconds ? g.periodSeconds / 3600 : 0;
  return <div class="cp-gr"><div class="cp-grt"><span class="gtype">{grantTypeLabel(g.kind)}</span><span>{hours ? `${g.amount} ${g.asset} every ${hours} hours` : `Up to ${g.amount} ${g.asset}`}</span><span class={`pill ${pill}`}>{label}</span></div>
    <div class={`gprog${usage ? "" : " unavailable"}`} role={usage ? "progressbar" : "img"} aria-label={usage ? "Grant spending" : "Grant spending unavailable"} aria-valuemin={usage ? 0 : undefined} aria-valuemax={usage ? 100 : undefined} aria-valuenow={usage?.percent}><i style={{ width: `${usage?.percent ?? 0}%` }} /></div>
    <div class="cp-grs"><span>{usage ? `${usage.remaining} of ${usage.limit} ${g.asset} left${usage.periodSeconds ? " this period" : ""}` : "Usage unavailable"}</span><span>{label === "Active" ? <>Ends in <b><Countdown until={g.expiresAt * 1000} /></b></> : label}</span></div></div>;
}

function ContactActivity({ rows, first, quote }: { rows: ContactActivityRow[]; first: string; quote: ActivityUSDQuote | null }) {
 const [selected, setSelected] = useState<ContactActivityRow | null>(null);
 const chainId=useStore(store,(s)=>s.settings?.activeRpcId);
 useLayoutEffect(()=>setSelected(null),[chainId]);
  return <div class="cp-sec"><div class="cp-sh"><h3>Activity</h3>{!!rows.length && <span class="cp-muted" style={{ margin: 0 }}>{rows.length} transaction{rows.length === 1 ? "" : "s"}</span>}</div>
    {rows.length ? <div class="cp-table"><Table columns={[{ label: "Asset" }, { label: "Type" }, { label: "Amount", cls: "r" }, { label: "Value", cls: "r hs" }, { label: "Status" }]}>
      {rows.slice(0, 8).map((row) => {
        const usd = contactUSD(row, quote);
        return <tr key={row.id} class={row.hash ? "contact-transaction" : ""} tabIndex={row.hash ? 0 : undefined} aria-label={row.hash ? `View transaction: ${row.incoming ? "received" : "sent"} ${row.amount} ${row.asset}` : undefined} onClick={() => row.hash && setSelected(row)} onKeyDown={(e) => { if (row.hash && (e.key === "Enter" || e.key === " ")) { e.preventDefault(); setSelected(row); } }} title={row.hash ? `Transaction ${row.hash}` : undefined}>
        <td><span class="cp-token"><TokBadge sym={row.asset} size={20} />{row.asset}</span></td><td><span class={`side-p ${row.incoming ? "in" : "out"}`}>{row.incoming ? "Received" : "Sent"}</span></td>
        <td class={`r${row.incoming ? " pos" : ""}`}>{row.incoming ? "+" : "−"}{row.amount} {row.asset}</td><td class="r hs mut" title={usd && quote ? `Current Chainlink ${quote.asset}/USD price at block ${quote.block}; updated ${new Date(quote.updatedAtMs).toLocaleString()}. This is a current estimate, not the value at transfer time.` : "No validated oracle price is available for this asset on this network"}>{usd ?? "—"}</td><td class="mut">{row.state}</td></tr>; })}
    </Table></div> : <p class="cp-muted">No transactions with {first} yet.</p>}
    {quote && <p class="cp-muted">USD estimates use current Chainlink prices, not prices at transfer time. Oracle updated {new Date(quote.updatedAtMs).toLocaleString()}.</p>}
    {selected && <ContactTransaction row={selected} onClose={() => setSelected(null)} />}
  </div>;
}

function RequestPopover({ anchor, c, onClose }: { anchor: HTMLElement | null; c: ContactView; onClose: () => void }) {
  const wallet = useStore(store, (s) => s.wallet?.address);
  const [amount, setAmount] = useState(""); const [asset, setAsset] = useState("ETH"); const [error, setError] = useState(""); const [busy, setBusy] = useState(false);
  const ref = useRef<HTMLInputElement>(null);
  useLayoutEffect(() => { if (anchor) { setAmount(""); setError(""); const t = window.setTimeout(() => ref.current?.focus(), 50); return () => window.clearTimeout(t); } return undefined; }, [anchor]);
  async function create() {
    setBusy(true); setError("");
    try { const result = await desktopAPI.createPaymentRequest({ amount, asset }); await writeClipboard(result.url); toast(`Request for ${amount} ${asset} copied. Send it to ${firstName(c)}.`); onClose(); }
    catch (err) { setError(describeThrown(err).title); ref.current?.focus(); }
    finally { setBusy(false); }
  }
  return <Popover anchor={anchor} open={!!anchor} onClose={onClose} align="right"><div style={{ width: "300px", padding: "6px" }}>
    <div class="ph" style={{ padding: "4px 4px 10px" }}>Ask {firstName(c)} to pay you</div><div class="fgrid" style={{ gridTemplateColumns: "1fr 90px" }}>
      <div class="fi"><input id="rqA" ref={ref} value={amount} onInput={(e) => { setAmount(e.currentTarget.value); setError(""); }} placeholder="Amount" inputMode="decimal" aria-label="Amount" aria-invalid={!!error || undefined} /></div>
      <div class="fi"><select id="rqT" value={asset} onChange={(e) => setAsset(e.currentTarget.value)} aria-label="Token"><option>ETH</option><option>USDC</option></select></div></div>
    {error && <div class="gerr" role="alert">{error}</div>}<Button variant="pri" sm disabled={busy || !wallet} style={{ width: "100%", marginTop: "10px" }} onClick={() => void create()}>{busy ? "Creating…" : "Create link and share"}</Button>
    <p style={{ marginTop: "8px", fontSize: "12px", color: "var(--faint)" }}>{wallet ? "Copies a payment link for your address with the amount filled in." : "Connect a wallet or set a watch address to request a payment."}</p>
  </div></Popover>;
}

function ContactPane({ c, data, busy, onRequest, onEdit, onFavourite }: { c: ContactView; data: ContactData; busy: boolean; onRequest: (el: HTMLElement) => void; onEdit: () => void; onFavourite: () => void }) {
  const rows = contactActivity(c, data.activity, data.memory, data.chainId);
  const grants = data.grants.filter((g) => g.recipients.some((r) => r.toLowerCase() === c.address.toLowerCase()));
  const active = grants.filter((g) => grantPill(g)[1] === "Active").length;
  return <><div class="cp-h"><ContactAvatar name={c.label} cls="xl" /><div class="cp-id"><div class="cp-n"><h2>{c.label}</h2>
    <button type="button" class="xbtn" disabled={busy} aria-pressed={!!c.favourite} title={c.favourite ? "Remove from favourites" : "Add to favourites"} aria-label={c.favourite ? "Remove from favourites" : "Add to favourites"} onClick={onFavourite}><IStar on={!!c.favourite} /></button></div>
    <button type="button" class="cp-addr mono" onClick={() => void copyText(c.address, "Address copied")}>{c.ens ? <>{c.ens} · {short(c.address)}</> : short(c.address)} <ICopy /></button>{c.note && <p class="cp-note">{c.note}</p>}</div>
    <div class="cp-acts"><Button variant="pri" onClick={() => void draftInNewChat(`Send 0.01 ETH to ${c.address}`)}><ISend />Pay</Button><Button onClick={(e) => onRequest(e.currentTarget)}><IRequest />Request</Button>
      <Button onClick={() => void copyText(`${c.label}\n${c.ens ? `${c.ens}\n` : ""}${c.address}`, `${firstName(c)}'s contact copied`)}><IShare />Share</Button><Button aria-label="Edit" onClick={onEdit}><IEdit /></Button></div></div>
    <div class="cp-k"><div><small>You sent</small><b title={contactTotal(rows, false)}>{contactTotal(rows, false)}</b><em>{rows.filter((r) => !r.incoming && r.state === "Confirmed").length} payments</em></div>
      <div><small>You received</small><b title={contactTotal(rows, true)} class={rows.some((r) => r.incoming && r.state === "Confirmed") ? "pos" : ""}>{contactTotal(rows, true)}</b><em>{rows.filter((r) => r.incoming && r.state === "Confirmed").length} payments</em></div>
      <div><small>Last activity</small><b>{rows[0] ? contactAgo(rows[0].time) : "None"}</b><em>{rows[0] ? rows[0].incoming ? "they paid you" : "you paid them" : "no payments yet"}</em></div><div><small>Grants</small><b>{active} active</b><em>{grants.length} in total</em></div></div>
    <div class="cp-sec"><div class="cp-sh"><h3>Grants</h3><Button sm onClick={() => { requestGrantDraft(c.address); navigate({ view: "approvals" }); }}><IPlus />New grant</Button></div>
      {grants.length ? grants.map((g) => <ContactGrantRow key={g.id} g={g} />) : <p class="cp-muted">No grants. A grant lets Verity pay {firstName(c)} within limits you approve once, without a wallet prompt each time.</p>}</div>
    <ContactActivity rows={rows} first={firstName(c)} quote={data.usdQuote} />
  </>;
}

function MyAddress() {
  const address = useStore(store, (s) => s.wallet?.address);
  const chain = useStore(store, (s) => s.settings?.rpcs.find((r) => r.isActive)?.chainId);
  if (!address) return null;
  return <div class="ct-me"><small>Your address</small><span class="mono">{short(address)}</span><button type="button" class="xbtn" title="Copy" aria-label="Copy your address" onClick={() => void copyText(address, "Your address copied")}><ICopy /></button>
    <button type="button" class="xbtn" title="Share" aria-label="Share your address" onClick={() => void copyText(`ethereum:${address}${chain ? `@${chain}` : ""}`, "Link to your address copied")}><IShare /></button></div>;
}

// Changes only the selected pane while preserving the list's scroll and search.
function usePaneSwap(key: string) {
  const ref = useRef<HTMLElement>(null); const first = useRef(true);
  useLayoutEffect(() => { const el = ref.current; if (first.current || !el) { first.current = false; return; } el.classList.remove("swap"); void el.offsetWidth; el.classList.add("swap"); }, [key]);
  return ref;
}

export function ContactsView() {
  const data = useContactData();
  const [query, setQuery] = useState(""); const [selected, setSelected] = useState<string | null>(null); const [mode, setMode] = useState<Mode>("view");
  const [busy, setBusy] = useState(false); const [formError, setFormError] = useState(""); const [addressInvalid, setAddressInvalid] = useState(false); const [removing, setRemoving] = useState(false);
  const [requestAnchor, setRequestAnchor] = useState<HTMLElement | null>(null);
  const sorted = [...data.contacts].sort((a, b) => Number(!!b.favourite) - Number(!!a.favourite) || a.label.localeCompare(b.label));
  const sel = data.contacts.some((c) => c.id === selected) ? selected : sorted[0]?.id ?? null;
  const chosen = data.contacts.find((c) => c.id === sel);
  const paneRef = usePaneSwap(`${sel}|${mode}`);
  function choose(id: string) { setSelected(id); setMode("view"); setRequestAnchor(null); setRemoving(false); setFormError(""); }
  function start(mode: Mode) { setMode(mode); setFormError(""); setAddressInvalid(false); setRemoving(false); setRequestAnchor(null); }
  async function save(name: string, address: string, note: string) {
    const label = name.trim(), target = address.trim();
    if (!label) return setFormError("Add a name.");
    if (!ADDRESS.test(target) && !/^.+\.eth$/i.test(target)) { setAddressInvalid(true); return setFormError("Enter a 0x address with 40 characters, or a name ending in .eth."); }
    setBusy(true); setFormError("");
    try {
      const previous = new Set(data.contacts.map((c) => c.id));
      const request = { label, address: target, note, favourite: mode === "edit" ? !!chosen?.favourite : false };
      const r = mode === "edit" && chosen ? await desktopAPI.updateContact({ ...request, id: chosen.id }) : await desktopAPI.addContact(request);
      data.setContacts(r.contacts); setSelected(mode === "edit" ? sel : r.contacts.find((c) => !previous.has(c.id))?.id ?? null); setMode("view"); toast(mode === "edit" ? "Contact updated" : `${label} added to contacts`);
    } catch (err) { if (errorCode(err) === "lookalike_contact") { setAddressInvalid(true); setFormError(errorMessage(err)); } else if (errorCode(err) === "canceled") toast(describeThrown(err).title, "neutral"); else setFormError(describeThrown(err).title); }
    finally { setBusy(false); }
  }
  async function favourite() {
    if (!chosen || busy) return; setBusy(true);
    try { const r = await desktopAPI.updateContact({ id: chosen.id, label: chosen.label, address: chosen.address, note: chosen.note ?? "", favourite: !chosen.favourite }); data.setContacts(r.contacts); setSelected(chosen.id); }
    catch (err) { toast(describeThrown(err).title, "error"); } finally { setBusy(false); }
  }
  async function remove() {
    if (!chosen) return; setBusy(true);
    try { data.setContacts((await desktopAPI.deleteContact({ id: chosen.id })).contacts); toast(`${chosen.label} removed.`); setSelected(null); setMode("view"); }
    catch (err) { toast(describeThrown(err).title, "error"); } finally { setBusy(false); setRemoving(false); }
  }
  async function changeAsset(asset: string) {
    if (!chosen) return;
    try { data.setMemory(await desktopAPI.setPreferences({ contactAssets: { [chosen.id]: asset } })); toast("Preference saved."); }
    catch (err) { toast(describeThrown(err).title, "error"); }
  }
  return <div class="scroller"><div class="page" id="ctPage"><div class="ct-top"><div><TitleInfo title="Contacts">Pay, request or set up a grant without copying addresses. In chat, use a name: “Send 0.01 ETH to Bob”.</TitleInfo></div><MyAddress /></div>
    {data.loadError && <div class="gerr" role="alert">{data.loadError}</div>}<div class="ct-wrap"><aside class="ct-list"><div class="ct-lh"><div class="search"><input id="kQ" placeholder="Search" aria-label="Search contacts" value={query} onInput={(e) => setQuery(e.currentTarget.value)} /><svg class="i" viewBox="0 0 16 16" aria-hidden="true"><circle cx="7" cy="7" r="4.5" /><path d="m10.5 10.5 3 3" /></svg></div><Button sm variant="pri" data-kadd aria-label="New contact" onClick={() => start("new")}><IPlus /></Button></div>
      <div class="ct-items" id="ctItems"><ContactList data={data} query={query} selected={sel} mode={mode} onSelect={choose} /></div></aside>
      <section class="ct-pane" id="ctPane" ref={paneRef}>{mode !== "view" ? <><ContactForm key={`${mode}-${sel}`} contact={mode === "edit" ? chosen : undefined} busy={busy} error={formError} addressInvalid={addressInvalid} memory={data.memory} onEdit={() => { setFormError(""); setAddressInvalid(false); }} onCancel={() => start("view")} onSave={(n, a, note) => void save(n, a, note)} onDelete={() => setRemoving(true)} onAsset={(asset) => void changeAsset(asset)} />
        {removing && chosen && <InlineConfirm destructive message={`Remove ${chosen.label}?`} detail="Drafts that name this contact stop at review until it is saved again." confirmLabel="Remove" onCancel={() => setRemoving(false)} onConfirm={() => void remove()} />}</> : chosen ? <ContactPane key={chosen.id} c={chosen} data={data} busy={busy} onRequest={setRequestAnchor} onEdit={() => start("edit")} onFavourite={() => void favourite()} /> : <div class="ct-empty" style={{ padding: "80px 0" }}>{data.ready ? "Pick a contact, or add one." : "Loading contacts…"}</div>}</section></div>
    {chosen && <RequestPopover key={chosen.id} anchor={requestAnchor} c={chosen} onClose={() => setRequestAnchor(null)} />}
  </div></div>;
}
