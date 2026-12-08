import type { Order } from "./types";

type State = "done" | "now" | "later" | "problem";
type Station = { label: string; state: State };

const words: Record<State, string> = { done: "تم", now: "دلوقتي", later: "لسه", problem: "مشكلة" };
const marks: Record<State, string> = { done: "✓", now: "●", later: "○", problem: "✕" };

export const statusText: Record<Order["status"], string> = {
  open: "مستني الدفعة الجاية",
  batched: "اتجمع في دفعة، مستني التنفيذ",
  filled: "اتنفذ بالكامل",
  partially_filled: "اتنفذ جزء، والباقي رجع لرصيدك",
  unfilled: "ماتنفذش، وفلوسك أو أسهمك رجعت",
};

export function stations(o: Order): Station[] {
  const batched = o.batch_id !== null || o.batch_status !== null;
  const finished = o.status === "filled" || o.status === "partially_filled" || o.status === "unfilled";

  let broker: Station = { label: "عند السمسار", state: "later" };
  if (o.broker_status === "rejected") broker = { label: "السمسار رفض", state: "problem" };
  else if (o.broker_status === "done") broker = { label: "السمسار رد", state: "done" };
  else if (o.broker_status !== null) broker = { label: "عند السمسار", state: "now" };
  // No broker order on a settled batch: buys and sells covered each other.
  else if (o.batch_status === "settled") broker = { label: "اتقاصّ جوه", state: "done" };

  let result: Station = { label: "النتيجة", state: "later" };
  if (o.status === "filled") result = { label: "اتنفذ", state: "done" };
  if (o.status === "partially_filled") result = { label: "اتنفذ جزء", state: "done" };
  if (o.status === "unfilled") result = { label: "ماتنفذش", state: "problem" };

  return [
    { label: o.side === "buy" ? "اتحجز المبلغ" : "اتحجزت الأسهم", state: "done" },
    { label: "اتجمع في دفعة", state: batched || finished ? "done" : "later" },
    broker,
    result,
  ];
}

export function Journey({ order }: { order: Order }) {
  return (
    <ol className="journey" aria-label="رحلة الطلب">
      {stations(order).map((s, i) => (
        <li key={i} className={s.state}>
          <span className="mark" aria-hidden="true">{marks[s.state]}</span>
          <span>{s.label}</span>
          <span className="sr-only">: {words[s.state]}</span>
        </li>
      ))}
    </ol>
  );
}
