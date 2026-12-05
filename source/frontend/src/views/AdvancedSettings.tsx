import { useEffect, useState } from "preact/hooks";
import type { ComponentChildren } from "preact";
import {
  desktopAPI,
  type ExecutionConfig,
  type FoundService,
  type GetStatusResponse,
  type ServiceMode,
  type ServiceName,
  type ServiceView,
} from "../bridge/api";
import { describeThrown, errorCode, type ErrorCopy } from "../lib/errors";
import { SEPOLIA } from "../lib/format";
import { useStore } from "../lib/store";
import { store, toast } from "../state/app";
import { Badge, InfoTip, Skeleton, TextField, useFieldId } from "../ui/controls";
import { Button } from "../verity/SettingsButton";
import { Banner } from "../ui/feedback";
import { stateText, stateTone, type StatusState } from "./StatusPanel";

// Design 3.2, 3.3 and 5.6. Advanced has one control per bundled service, and Network has the
// switches for the services a user turns on and off. Both read the page's one status answer, and
// each change shows the status that Go answers with.

// The payment check's choices say who runs the check: a simulator on this Mac, or the
// RPC provider of the active network, which then sees each payment before you approve it.
const PAY_LABELS: Partial<Record<ServiceMode, string>> = {
  own: "My own simulator",
  off: "RPC provider (remote)",
};

export const serviceLabel: Record<ServiceName, string> = {
  tor: "Tor",
  sim: "Payment simulator",
  localnet: "Local test network",
  helios: "Chain data verification",
  detector: "Privacy detector",
};

const modes: ServiceMode[] = ["included", "own", "off"];

const modeLabel: Record<ServiceMode, string> = {
  included: "Included with the app",
  own: "My own",
  off: "Off",
};

// The address field of My own. Chain data in My own is the light client of the active network, so
// it has no field.
const ownField: Partial<Record<ServiceName, { label: string; placeholder: string; help: string }>> = {
  tor: {
    label: "Your Tor address",
    placeholder: "127.0.0.1:9050",
    help: "The address where the Tor you run on this Mac accepts connections.",
  },
  sim: {
    label: "Your simulator address",
    placeholder: "http://127.0.0.1:8545",
    help: "An Anvil node you run on this Mac, separate from your active network.",
  },
  detector: {
    label: "Your detector address",
    placeholder: "127.0.0.1:42873",
    help: "The privacy detector you run on this Mac. Pair it under Privacy.",
  },
};

// What the page says about a program found on the usual port of a service the user may run.
const foundText: Partial<Record<ServiceName, (addr: string) => string>> = {
  tor: (addr) => `Found Tor on this Mac at ${addr}.`,
  sim: (addr) => `Found a simulator on this Mac at ${addr}.`,
};

// The named list of Sepolia consensus servers (design 6.3). Until the team chooses the list, it holds
// the server that PR #10 used. Go checks the ID against its own copy of the list.
export const consensusServers = [
  { id: "chainsafe-lodestar", name: "ChainSafe Lodestar", host: "lodestar-sepolia.chainsafe.io" },
];
// The ID Go saves for the user's own consensus server (audit gap UC1).
const CUSTOM_CONSENSUS = "custom";

export interface ExecState {
  config: ExecutionConfig | null;
  error: ErrorCopy | null;
  set: (config: ExecutionConfig) => void;
}

// The page loads the execution settings once, for the Network switches and for Advanced.
export function useExecutionConfig(): ExecState {
  const [config, setConfig] = useState<ExecutionConfig | null>(null);
  const [error, setError] = useState<ErrorCopy | null>(null);
  useEffect(() => {
    desktopAPI
      .getExecutionConfig()
      .then((c) => setConfig(c))
      .catch((err: unknown) => setError(describeThrown(err)));
  }, []);
  return { config, error, set: setConfig };
}

type Outcome = "ok" | "canceled" | "failed";

// One change at a time per control. A canceled system dialog changes nothing, so it is a short
// note and not an error.
export function useChange(): { busy: boolean; error: ErrorCopy | null; run: (call: () => Promise<void>) => Promise<Outcome> } {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ErrorCopy | null>(null);
  async function run(call: () => Promise<void>): Promise<Outcome> {
    setBusy(true);
    setError(null);
    try {
      await call();
      return "ok";
    } catch (err) {
      if (errorCode(err) === "canceled") {
        toast("Canceled. Nothing changed.");
        return "canceled";
      }
      setError(describeThrown(err));
      return "failed";
    } finally {
      setBusy(false);
    }
  }
  return { busy, error, run };
}

export function ChangeError({ error }: { error: ErrorCopy | null }) {
  if (!error) {
    return null;
  }
  return (
    <Banner tone="error" title={error.title} live>
      {error.detail}
    </Banner>
  );
}

// The state in Go's words, and Restart for a stopped service the app can start again (design 3.4).
export function ServiceState({ view, status }: { view: ServiceView; status: StatusState }) {
  const change = useChange();
  const label = serviceLabel[view.service];
  return (
    <>
      <div class="service-state">
        <p class="field-help">
          {view.mode !== "off" && <Badge tone={stateTone[view.state]}>{stateText[view.state]}</Badge>} {view.message}
        </p>
        {view.state === "stopped" && view.canRestart && (
          <Button
            size="sm"
            busy={change.busy}
            aria-label={`Restart ${label}`}
            onClick={() =>
              void change.run(async () => status.apply(await desktopAPI.restartService({ service: view.service })))
            }
          >
            Restart
          </Button>
        )}
      </div>
      <ChangeError error={change.error} />
    </>
  );
}

function setMode(status: StatusState, service: ServiceName, mode: ServiceMode, ownAddr = ""): Promise<void> {
  return desktopAPI.setServiceMode({ service, mode, ownAddr }).then((res: GetStatusResponse) => status.apply(res));
}

export function ServiceControl({
  view,
  status,
  found,
  label = serviceLabel[view.service],
  blocked,
  noOff = false,
  labels,
  onApplied,
  children,
}: {
  view: ServiceView;
  status: StatusState;
  found: FoundService | undefined;
  label?: string;
  // Why the service cannot turn on now, or undefined.
  blocked?: string | undefined;
  // The service is required now, so Off is not offered.
  noOff?: boolean;
  // Names for the choices where the generic ones are unclear.
  labels?: Partial<Record<ServiceMode, string>>;
  // Runs after a saved change, to reload what the change also touched.
  onApplied?: () => Promise<void>;
  children?: ComponentChildren;
}) {
  const field = ownField[view.service];
  const groupId = useFieldId("svc");
  // A choice that waits for Go, or My own that waits for its address.
  const [pick, setPick] = useState<ServiceMode | null>(null);
  const [addr, setAddr] = useState(view.ownAddr);
  const change = useChange();
  const shown = pick ?? view.mode;

  async function apply(mode: ServiceMode, ownAddr = ""): Promise<void> {
    setPick(mode);
    const outcome = await change.run(async () => {
      await setMode(status, view.service, mode, ownAddr);
      await onApplied?.();
    });
    // A refused address keeps its field open, so the user can correct it.
    if (outcome !== "failed" || mode !== "own" || !field) {
      setPick(null);
    }
  }

  function choose(mode: ServiceMode): void {
    if (mode === "own" && field) {
      setAddr(view.ownAddr);
      setPick("own");
      return;
    }
    void apply(mode);
  }

  const editing = shown === "own" && !!field;
  const unchanged = pick === null && addr.trim() === view.ownAddr;
  // Design 5.6: a found program is only offered. The app switches to it on this click alone.
  const offer = found && !(view.mode === "own" && view.ownAddr === found.addr) ? foundText[view.service] : undefined;
  return (
    <div class={`row${editing ? " is-open" : ""}`}>
      <div class="row-main">
        <div class="row-text">
          <p class="row-title" id={groupId}>
            {label}
          </p>
          <div class="radio-list radio-inline" role="radiogroup" aria-labelledby={groupId}>
            {modes.filter((m) => !(noOff && m === "off")).map((m) => (
              <label key={m} class={`radio-row${shown === m ? " is-selected" : ""}`}>
                <input
                  type="radio"
                  class="radio"
                  name={groupId}
                  checked={shown === m}
                  disabled={change.busy || (!!blocked && m !== "off" && view.mode === "off")}
                  onChange={() => choose(m)}
                />
                <span class="radio-name">{labels?.[m] ?? modeLabel[m]}</span>
              </label>
            ))}
          </div>
          {shown === "own" && view.service === "helios" && (
            <p class="field-help">Your own light client answers for the active network.</p>
          )}
          {editing && field && (
            <div class="row-form">
              <TextField
                label={field.label}
                mono
                value={addr}
                placeholder={field.placeholder}
                help={field.help}
                onInput={setAddr}
              />
              <div class="row-form-actions">
                {pick === "own" && !change.busy && (
                  <Button size="sm" variant="quiet" onClick={() => setPick(null)}>
                    Cancel
                  </Button>
                )}
                <Button
                  size="sm"
                  variant="primary"
                  busy={change.busy}
                  disabled={!addr.trim() || unchanged}
                  aria-label={unchanged ? `${label} uses this address` : `Use this address for ${label}`}
                  onClick={() => void apply("own", addr.trim())}
                >
                  {unchanged ? "In use" : "Use this address"}
                </Button>
              </div>
            </div>
          )}
          {offer && found && (
            <div class="service-state">
              <p class="field-help">{offer(found.addr)}</p>
              <Button size="sm" busy={change.busy && pick === "own"} disabled={change.busy} onClick={() => void apply("own", found.addr)}>
                Use the one already running
              </Button>
            </div>
          )}
          {blocked && view.mode === "off" ? <p class="field-help">{blocked}</p> : <ServiceState view={view} status={status} />}
          <ChangeError error={change.error} />
          {children && <div class="svc-extra">{children}</div>}
        </div>
      </div>
    </div>
  );
}

// Programs already running on the usual ports of Tor and Anvil (design 5.6). A failed look offers nothing.
export function useFoundServices(): FoundService[] {
  const [found, setFound] = useState<FoundService[]>([]);
  useEffect(() => {
    let alive = true;
    desktopAPI
      .discoverOwnServices()
      .then((r) => {
        if (alive) {
          setFound(r.services);
        }
      })
      .catch(() => undefined);
    return () => {
      alive = false;
    };
  }, []);
  return found;
}

// Who runs Tor, the payment simulator and chain data verification: included, your own, or off.
export function PrivacyChecks({ status, exec }: { status: StatusState; exec: ExecState }) {
  const found = useFoundServices();
  const settings = useStore(store, (s) => s.settings);
  const sepolia = settings?.rpcs.find((r) => r.isActive)?.chainId === SEPOLIA;
  if (!status.status) {
    return status.error ? (
      <Banner tone="error" title="The services could not be read.">{status.error.title}</Banner>
    ) : (
      <div class="card card-pad-sm" aria-busy="true"><Skeleton lines={3} /></div>
    );
  }
  const views = status.status.services;
  const control = (name: ServiceName, label: string, extra?: ComponentChildren, blocked?: string) => {
    const view = views.find((v) => v.service === name);
    // The payment check's Off is "RPC provider (remote)", which also turns the provider fallback on.
    const sim = name === "sim";
    return view ? (
      <ServiceControl
        view={view}
        status={status}
        found={found.find((f) => f.service === name)}
        label={label}
        blocked={blocked}
        {...(sim ? { labels: PAY_LABELS, onApplied: async () => exec.set(await desktopAPI.getExecutionConfig()) } : {})}
      >
        {extra}
      </ServiceControl>
    ) : null;
  };
  const helios = views.find((v) => v.service === "helios");
  return (
    <div class="card">
      {control("tor", "Hide my IP address with Tor")}
      {control("sim", "Check payments before signing")}
      {control(
        "helios",
        "Verify chain data on this Mac",
        helios?.mode === "included" ? <ConsensusPicker exec={exec} status={status} /> : null,
        sepolia ? undefined : "Only for the Sepolia test network."
      )}
    </div>
  );
}

// The SearXNG server the assistant searches the web with.
export function WebSearchSettings({ exec }: { exec: ExecState }) {
  const config = exec.config;
  const [search, setSearch] = useState("");
  const change = useChange();
  useEffect(() => {
    setSearch(config?.searchUrl ?? "");
  }, [config?.searchUrl]);
  if (!config) {
    return exec.error ? <Banner tone="error" title={exec.error.title} /> : null;
  }
  async function save(): Promise<void> {
    if (!config) {
      return;
    }
    const outcome = await change.run(async () => exec.set(await desktopAPI.setExecutionConfig({ ...config, searchUrl: search.trim() })));
    if (outcome === "ok") {
      toast("Search address saved.");
    }
  }
  return (
    <div class="row-form">
      <TextField
        label="Search address"
        info={<p>Optional. The SearXNG server the assistant uses to search the web. Enter only the start of the address.</p>}
        mono
        value={search}
        placeholder="https://search.example.org"
        onInput={setSearch}
      />
      <div class="row-form-actions">
        <Button size="sm" busy={change.busy} disabled={search.trim() === config.searchUrl} onClick={() => void save()}>
          Save
        </Button>
      </div>
      <ChangeError error={change.error} />
    </div>
  );
}

function ConsensusPicker({ exec, status }: { exec: ExecState; status: StatusState }) {
  const groupId = useFieldId("consensus");
  const change = useChange();
  // The server being saved shows as picked until Go answers.
  const [pending, setPending] = useState<string | null>(null);
  // "Your own server" opens the address field; Go saves it only with an address.
  const [ownOpen, setOwnOpen] = useState(false);
  const [url, setUrl] = useState("");
  const config = exec.config;
  useEffect(() => {
    setUrl(config?.heliosConsensusUrl ?? "");
  }, [config?.heliosConsensusUrl]);
  if (!config) {
    return null;
  }
  const picked = pending ?? (ownOpen ? CUSTOM_CONSENSUS : config.heliosConsensus);
  async function choose(id: string, customUrl = ""): Promise<void> {
    if (!config) {
      return;
    }
    setPending(id);
    const req = id === CUSTOM_CONSENSUS ? { consensus: id, url: customUrl } : { consensus: id };
    const outcome = await change.run(async () => {
      status.apply(await desktopAPI.setHeliosConsensus(req));
      // Go stores the address in a canonical form; reload it so the field shows what is saved.
      exec.set(await desktopAPI.getExecutionConfig());
    });
    if (outcome === "ok") {
      setOwnOpen(false);
    }
    setPending(null);
  }
  return (
    <div class="consensus-picker">
      <div class="consensus-head">
        <p class="row-title" id={groupId}>
          Consensus server
        </p>
        <InfoTip label="consensus server">Chain data verification compares the network's answers with the server you pick. Nothing is picked for you.</InfoTip>
      </div>
      <div class="radio-list" role="radiogroup" aria-labelledby={groupId}>
        {consensusServers.map((s) => (
          <label key={s.id} class={`radio-row${picked === s.id ? " is-selected" : ""}`}>
            <input
              type="radio"
              class="radio"
              name={groupId}
              checked={picked === s.id}
              disabled={change.busy}
              onChange={() => void choose(s.id)}
            />
            <span class="radio-text">
              <span class="radio-name">{s.name}</span>
              <span class="radio-meta">{s.host} sees your IP address. Turn on Tor to hide it.</span>
            </span>
          </label>
        ))}
        <label class={`radio-row${picked === CUSTOM_CONSENSUS ? " is-selected" : ""}`}>
          <input
            type="radio"
            class="radio"
            name={groupId}
            checked={picked === CUSTOM_CONSENSUS}
            disabled={change.busy}
            onChange={() => setOwnOpen(true)}
          />
          <span class="radio-text">
            <span class="radio-name">Your own server</span>
            <span class="radio-meta">A public https beacon server you trust. It sees your IP address unless Tor is on.</span>
          </span>
        </label>
      </div>
      {picked === CUSTOM_CONSENSUS && (
        <div class="row-form">
          <TextField
            label="Consensus server address"
            mono
            value={url}
            placeholder="https://beacon.example.org"
            help="The start of a Sepolia beacon API address. Access Layer compares the server's checkpoint with your network, and a server that disagrees stops verification."
            onInput={setUrl}
          />
          <div class="row-form-actions">
            <Button
              size="sm"
              busy={change.busy}
              disabled={url.trim() === "" || (config.heliosConsensus === CUSTOM_CONSENSUS && url.trim() === config.heliosConsensusUrl)}
              onClick={() => void choose(CUSTOM_CONSENSUS, url.trim())}
            >
              Use this server
            </Button>
          </div>
        </div>
      )}
      <ChangeError error={change.error} />
    </div>
  );
}
