import { useEffect, useState } from "preact/hooks";
import { desktopAPI, subscribeNotices, type WatchAlertView } from "../bridge/api";
import { Button } from "../verity/SettingsButton";

// Contract watcher (DA-99): an alert that holds a venue blocks new reviews there until the user
// acknowledges it, so it shows on the Wallet page. Every other alert stays out of the page.

const venueNames: Record<string, string> = {
  uniswap: "Uniswap",
  aave: "Aave V3",
  lido: "Lido",
  gmx: "GMX V2",
  cctp: "Circle CCTP",
  bridge: "the canonical bridges",
  flash: "flash arbitrage",
};

export function VenueHolds() {
  const [alerts, setAlerts] = useState<WatchAlertView[]>([]);
  const [busy, setBusy] = useState(0);
  const [revision, setRevision] = useState(0);

  useEffect(() => {
    let current = true;
    desktopAPI.listWatchAlerts(true).then((list) => current && setAlerts(list.alerts)).catch(() => undefined);
    return () => {
      current = false;
    };
  }, [revision]);

  // A new alert refreshes at once; otherwise with the watcher's 30 s pass.
  useEffect(() => {
    const stop = subscribeNotices((notice) => {
      if (notice.kind === "watch.alert") setRevision((r) => r + 1);
    });
    const timer = setInterval(() => setRevision((r) => r + 1), 30_000);
    return () => {
      stop();
      clearInterval(timer);
    };
  }, []);

  async function acknowledge(id: number) {
    setBusy(id);
    try {
      setAlerts((await desktopAPI.ackWatchAlert(id)).alerts);
      setRevision((r) => r + 1);
    } catch {
      // A declined native dialog keeps the alert.
    } finally {
      setBusy(0);
    }
  }

  const blocking = alerts.filter((a) => a.holdVenue);
  if (!blocking.length) return null;
  return (
    <section class="group" aria-labelledby="w-holds">
      <h2 class="group-title" id="w-holds">Blocked by a contract change</h2>
      <div class="card card-pad">
        {blocking.map((a) => (
          <p role="alert" key={a.id}>
            A contract changed on chain, so new reviews for {venueNames[a.holdVenue!] ?? a.holdVenue} are blocked until you acknowledge it. {a.message}{" "}
            <Button size="sm" busy={busy === a.id} onClick={() => void acknowledge(a.id)}>
              Acknowledge
            </Button>
          </p>
        ))}
      </div>
    </section>
  );
}
