import { useCallback } from "react";
import { api } from "./api";
import { Journey, statusText } from "./Journey";
import { OrderForm } from "./OrderForm";
import type { Balance, Order, Price } from "./types";
import { Alert, Ltr, Money, Shares, usePoll } from "./ui";

export function Investor({ userKey }: { userKey: string }) {
  const load = useCallback(async () => {
    const token = userKey;
    const [balances, orders, prices] = await Promise.all([
      api<Balance[] | null>("/v1/balances", { token }),
      api<Order[]>("/v1/orders", { token }),
      api<Price[]>("/v1/demo/prices", { token }),
    ]);
    return { balances: balances ?? [], orders, prices };
  }, [userKey]);
  const { data, error, refresh } = usePoll(load);

  if (!data) return error ? <Alert>{error}</Alert> : <p>بنجيب بياناتك…</p>;

  const cash = data.balances.find((b) => b.asset === "EGP") ?? { available: 0, reserved: 0 };
  const shares = data.balances.filter((b) => b.asset !== "EGP" && b.available + b.reserved > 0);

  return (
    <>
      {error && <Alert>{error}</Alert>}
      <section className="wallet" aria-label="رصيدك">
        <div>
          <h2>المتاح للشراء</h2>
          <p className="big"><Money n={cash.available} /></p>
          {cash.available === 0 && cash.reserved === 0 && <p className="hint">رصيدك صفر. ضيف إيداع من "ورا الكواليس".</p>}
        </div>
        <div>
          <h2>محجوز لطلباتك</h2>
          <p className="mid"><Money n={cash.reserved} /></p>
        </div>
        <div>
          <h2>أسهمي</h2>
          {shares.length === 0 ? (
            <p className="hint">لسه معندكش أسهم.</p>
          ) : (
            <ul className="plain">
              {shares.map((b) => (
                <li key={b.asset}>
                  <Ltr>{b.asset}</Ltr>: <Shares n={b.available} />
                  {b.reserved > 0 && <span className="hint"> ومحجوز للبيع <Shares n={b.reserved} /></span>}
                </li>
              ))}
            </ul>
          )}
        </div>
      </section>

      <div className="columns">
        <OrderForm userKey={userKey} prices={data.prices} balances={data.balances} onSent={() => void refresh()} />
        <section aria-labelledby="my-orders">
          <h2 id="my-orders">طلباتي</h2>
          {data.orders.length === 0 && <p className="hint">لسه مفيش طلبات. اختار سهم وابدأ بأي مبلغ.</p>}
          <ul className="orders">
            {data.orders.map((o) => (
              <li key={o.id}>
                <h3>
                  {o.side === "buy" ? "شراء" : "بيع"} <Ltr>{o.ticker}</Ltr>{" "}
                  {o.amount !== null ? <>بمبلغ <Money n={o.amount} /></> : <>كمية <Shares n={o.qty!} /></>}
                  <span className="hint"> طلب رقم <Ltr>{o.id}</Ltr></span>
                </h3>
                <Journey order={o} />
                <p className={`status ${o.status}`} aria-live="polite">{statusText[o.status]}</p>
                {o.filled_units !== null && o.filled_units > 0 && o.cash !== null && (
                  <p>
                    {o.side === "buy" ? "أخدت" : "بعت"} <Shares n={o.filled_units} />، {o.side === "buy" ? "ودفعت" : "وقبضت"} <Money n={o.cash} />
                  </p>
                )}
              </li>
            ))}
          </ul>
        </section>
      </div>
    </>
  );
}
