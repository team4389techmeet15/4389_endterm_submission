import { useState } from "preact/hooks";
import { dLong, MON } from "../lib/format";
import { Button } from "./Button";
import { Svg } from "./icons";

const WEEKDAYS = ["M", "T", "W", "T", "F", "S", "S"];

export interface DatePickerProps {
  min: Date;
  max: Date;
  start: Date;
  end: Date;
  onCancel: () => void;
  onSelect: (start: Date, end: Date) => void;
}

function sameDay(a: Date | null, b: Date): boolean {
  return !!a && a.getTime() === b.getTime();
}

// Lists the class names of one day cell, as the reference's dpHTML builds them.
function dayClass(d: Date, month: Date, min: Date, max: Date, s: Date | null, e: Date | null): string {
  const t = d.getTime();
  const s0 = s?.getTime();
  const e0 = e?.getTime();
  const a = s0 === undefined ? NaN : Math.min(s0, e0 ?? s0);
  const b = s0 === undefined ? NaN : Math.max(s0, e0 ?? s0);
  return [
    d.getMonth() !== month.getMonth() ? "out" : "",
    t < min.getTime() || t > max.getTime() ? "dis" : "",
    t === max.getTime() ? "today" : "",
    s && t === a ? "s" : "",
    s && e0 !== undefined && t === b ? "e" : "",
    s && e0 !== undefined && t > a && t < b ? "inr" : "",
    s && e0 !== undefined && a !== b && (t === a || t === b) ? "inr" : "",
  ].join(" ");
}

// Returns the days shown for a month: whole weeks from Monday.
function monthDays(month: Date): Date[] {
  const off = (month.getDay() + 6) % 7;
  const dim = new Date(month.getFullYear(), month.getMonth() + 1, 0).getDate();
  const rows = Math.ceil((off + dim) / 7);
  return Array.from({ length: rows * 7 }, (_, i) => new Date(month.getFullYear(), month.getMonth(), 1 - off + i));
}

// The reference's dpHTML range picker: month header, day grid, the chosen range and Cancel or Select.
export function DatePicker({ min, max, start, end, onCancel, onSelect }: DatePickerProps) {
  const [month, setMonth] = useState(new Date(end.getFullYear(), end.getMonth(), 1));
  const [s, setS] = useState<Date | null>(start);
  const [e, setE] = useState<Date | null>(end);
  const [hover, setHover] = useState<Date | null>(null);
  const e2 = e ?? hover;

  function pick(d: Date): void {
    if (!s || e) {
      setS(d);
      setE(null);
    } else if (d < s) {
      setE(s);
      setS(d);
    } else {
      setE(d);
    }
    if (d.getMonth() !== month.getMonth()) setMonth(new Date(d.getFullYear(), d.getMonth(), 1));
  }

  const sTxt = s ? dLong(e && e < s ? e : s) : "—";
  const eTxt = e && s ? dLong(e < s ? s : e) : "pick an end date";
  return (
    <>
      <div class="dp-h">
        <button type="button" aria-label="Previous month" onClick={() => setMonth(new Date(month.getFullYear(), month.getMonth() - 1, 1))}>
          <Svg size={12} stroke={1.8}><path d="m10 4-4 4 4 4" /></Svg>
        </button>
        <span class="mm"><span>{MON[month.getMonth()]}</span><span>{month.getFullYear()}</span></span>
        <button type="button" aria-label="Next month" onClick={() => setMonth(new Date(month.getFullYear(), month.getMonth() + 1, 1))}>
          <Svg size={12} stroke={1.8}><path d="m6 4 4 4-4 4" /></Svg>
        </button>
      </div>
      <div class="dp-g">
        {WEEKDAYS.map((w, i) => <span key={`w${i}`} class="wd">{w}</span>)}
        {monthDays(month).map((d) => (
          <button
            type="button"
            key={d.getTime()}
            class={dayClass(d, month, min, max, s, e2)}
            disabled={d < min || d > max}
            aria-label={dLong(d)}
            onClick={() => pick(d)}
            onMouseOver={() => s && !e && !sameDay(hover, d) && setHover(d)}
          >
            <span>{d.getDate()}</span>
          </button>
        ))}
      </div>
      <div class="dp-r">Range: <b>{sTxt}</b> – <b>{eTxt}</b></div>
      <div class="dp-f">
        <Button sm onClick={onCancel}>Cancel</Button>
        <Button sm variant="pri" disabled={!(s && e)} onClick={() => s && e && onSelect(s, e)}>Select</Button>
      </div>
    </>
  );
}
