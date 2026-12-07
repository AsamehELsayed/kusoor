import { useEffect, useRef, useState, type FormEvent } from "react";
import { api, ApiError, errorMessage } from "./api";
import { attemptFor } from "./idempotency";
import { formatUnits, parsePiastres, parseUnits } from "./money";
import type { Balance, Order, Price, Side } from "./types";
import { Alert, Field, Ltr, Money, Shares } from "./ui";

type Body = { side: Side; ticker: string; amount_piastres?: number; qty_units?: number };
type Sent = { body: Body; key: string };

type Props = { userKey: string; prices: Price[]; balances: Balance[]; onSent: () => void };

export function OrderForm({ userKey, prices, balances, onSent }: Props) {
  const [side, setSide] = useState<Side>("buy");
  const [picked, setPicked] = useState("");
  const [text, setText] = useState("");
  const [fieldError, setFieldError] = useState("");
  const [review, setReview] = useState<Body>();
  const [failure, setFailure] = useState("");
  const [sent, setSent] = useState<Sent & { id: number; repeated: boolean }>();
  const [busy, setBusy] = useState(false);
  const attempt = attemptFor(`order:${userKey}`);
  const sending = useRef(false); // state is too slow to stop a double click
  const reviewBox = useRef<HTMLDivElement>(null);
  // Bring the review into view for short screens and screen readers.
  useEffect(() => reviewBox.current?.focus(), [review]);

  const ticker = picked || prices[0]?.ticker || "";
  const price = prices.find((p) => p.ticker === ticker)?.price_piastres;
  const owned = balances.find((b) => b.asset === ticker)?.available ?? 0;
  const verb = side === "buy" ? "الشراء" : "البيع";

  function edit(change: () => void) {
    change();
    setReview(undefined);
    setFailure("");
    setFieldError("");
  }

  function check(e: FormEvent) {
    e.preventDefault();
    const n = side === "buy" ? parsePiastres(text) : parseUnits(text);
    if (n === null) {
      setFieldError(side === "buy" ? "اكتب مبلغ أكبر من صفر، بخانتين عشريتين بالكتير." : "اكتب كمية أكبر من صفر، بست خانات عشرية بالكتير.");
      return;
    }
    setFieldError("");
    setFailure("");
    setSent(undefined);
    setReview(side === "buy" ? { side, ticker, amount_piastres: n } : { side, ticker, qty_units: n });
  }

  async function send(body: Body, key: string, repeated: boolean) {
    if (sending.current) return;
    sending.current = true;
    setBusy(true);
    setFailure("");
    try {
      const order = await api<Order>("/v1/orders", { token: userKey, method: "POST", body, idempotencyKey: key });
      attempt.done();
      setSent({ body, key, id: order.id, repeated });
      setReview(undefined);
      setText("");
      onSent();
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) attempt.done();
      setFailure(errorMessage(err, body.side));
    } finally {
      sending.current = false;
      setBusy(false);
    }
  }

  return (
    <section aria-labelledby="new-order">
      <h2 id="new-order">طلب جديد</h2>
      <form onSubmit={check} noValidate>
        <fieldset className="switch">
          <legend>نوع الطلب</legend>
          {(["buy", "sell"] as const).map((s) => (
            <label key={s}>
              <input type="radio" name="side" checked={side === s} onChange={() => edit(() => { setSide(s); setText(""); })} />
              <span>{s === "buy" ? "شراء" : "بيع"}</span>
            </label>
          ))}
        </fieldset>
        <div className="field">
          <label htmlFor="ticker">السهم</label>
          <select id="ticker" value={ticker} onChange={(e) => edit(() => setPicked(e.target.value))}>
            {prices.map((p) => (
              <option key={p.ticker}>{p.ticker}</option>
            ))}
          </select>
          {price !== undefined && (
            <p className="hint">
              السعر المرجعي: <Money n={price} />
            </p>
          )}
        </div>
        <Field
          label={side === "buy" ? "المبلغ بالجنيه" : "الكمية بالسهم"}
          inputMode="decimal"
          dir="ltr"
          autoComplete="off"
          value={text}
          onChange={(e) => edit(() => setText(e.target.value))}
          error={fieldError}
          hint={side === "sell" ? <>المتاح عندك: <Ltr>{formatUnits(owned)}</Ltr> سهم</> : undefined}
        />
        {!review && (
          <button className="primary" type="submit" disabled={!ticker}>
            راجع الطلب
          </button>
        )}
      </form>

      {review && (
        <div className="review" role="group" aria-label="مراجعة الطلب" tabIndex={-1} ref={reviewBox}>
          <p>
            {review.side === "buy" ? "هتشتري من" : "هتبيع من"} <Ltr>{review.ticker}</Ltr>{" "}
            {review.amount_piastres !== undefined ? <>بمبلغ <strong><Money n={review.amount_piastres} /></strong></> : <>كمية <strong><Shares n={review.qty_units!} /></strong></>}
          </p>
          <p className="hint">السعر النهائي بيتحدد وقت التنفيذ، وممكن يختلف عن السعر المرجعي.</p>
          {failure && <Alert>{failure}</Alert>}
          <div className="actions">
            <button className="primary" type="button" disabled={busy} onClick={() => void send(review, attempt.keyFor(review), false)}>
              {busy ? "بيتبعت…" : failure ? "حاول تاني" : `أكد ${verb}`}
            </button>
            <button type="button" disabled={busy} onClick={() => edit(() => {})}>
              عدّل
            </button>
          </div>
        </div>
      )}

      <div aria-live="polite">
        {sent && !review && (
          <div className="receipt">
            <p>
              <span aria-hidden="true">✓ </span>
              {sent.repeated ? <>اتبعت تاني، ورجع نفس الطلب رقم <Ltr>{sent.id}</Ltr> من غير حجز جديد.</> : <>الطلب رقم <Ltr>{sent.id}</Ltr> اتسجل. تابعه في "طلباتي".</>}
            </p>
            {failure && <Alert>{failure}</Alert>}
            <button type="button" disabled={busy} onClick={() => void send(sent.body, sent.key, true)}>
              ابعت نفس الطلب تاني
            </button>
          </div>
        )}
      </div>
    </section>
  );
}
