import type { Destination } from "../../lib/format";
import { IconGlobe, IconLaptop } from "../../ui/icons";

// Describes the model destination for assistive technology without adding a visible composer chip.
export function DestinationBadge({ destination }: { destination: Destination | null }) {
  if (!destination) {
    return <span class="dest-badge" id="composer-destination">No model configured</span>;
  }
  const title = `${destination.hosted ? "Hosted" : "Local"} destination: ${destination.origin}, model ${destination.model}`;
  return (
    <span class="visually-hidden" id="composer-destination" title={title}>
      {destination.hosted ? <IconGlobe size={13} /> : <IconLaptop size={13} />}
      <span class="dest-scope">{destination.hosted ? destination.provider : "Local"}</span>
      <span class="dest-sep" aria-hidden="true">·</span>
      <span class="dest-detail">{destination.hosted ? destination.model : destination.provider}</span>
      {!destination.hosted && destination.model && <span class="dest-model">{destination.model}</span>}
      <span class="visually-hidden">
        {destination.hosted ? `. Messages are sent to ${destination.origin}.` : `. Messages stay on this computer at ${destination.origin}.`}
      </span>
    </span>
  );
}
