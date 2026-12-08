import { useCallback, useRef, useState, type FormEvent } from "react";
import { api, errorMessage } from "./api";
import { attemptFor } from "./idempotency";
import { parsePiastres } from "./money";
import type { Session } from "./session";
import type { Batch, Halt, Line } from "./types";
import { Alert, Field, Ltr, Money, Shares, usePoll } from "./ui";

type Props = { session: Session; change: (s: Session) => void; openInvestor: () => void };

export function Backstage({ session, change, openInvestor }: Props) {
  return (
    <>
      <section aria-labelledby="setup">
        <h2 id="setup">تجهيز التجربة</h2>
        <Field
          label="مفتاح الإدارة"
          type="password"
          dir="ltr"
          autoComplete="off"
          value={session.admin}
          onChange={(e) => change({ ...session, admin: e.target.value.trim() })}
          hint="الصق المفتاح اللي طبعه سكربت التشغيل. بيتنسي لما تقفل التبويب."
        />
        {session.admin && (
          <>
            <NewUser session={session} change={change} />
            <button
              type="button"
              className="link"
              onClick={() => change({ admin: "", keys: {}, user: "" })}
            >
              ابدأ من جديد (لو شغلت السكربت تاني)
            </button>
            {session.user && <Deposit key={session.user} admin={session.admin} user={session.user} openInvestor={openInvestor} />}
          </>
        )}
      </section>
      {session.admin && <Watch key={session.admin} admin={session.admin} />}
    </>
  );
}

function NewUser({ session, change }: { session: Session; change: (s: Session) => void }) {
  const [id, setID] = useState(String(Object.keys(session.keys).length + 1));
  const [error, setError] = useState("");
  const [failure, setFailure] = useState("");

  async function create(e: FormEvent) {
    e.preventDefault();
    if (!/^[1-9]\d{0,8}$/.test(id)) return setError("اكتب رقم صحيح أكبر من صفر.");
    setError("");
    setFailure("");
    try {
      const { key } = await api<{ key: string }>(`/v1/admin/users/${id}/keys`, { token: session.admin, method: "POST" });
      change({ ...session, keys: { ...session.keys, [id]: key }, user: id });
      setID(String(Number(id) + 1));
    } catch (err) {
      setFailure(errorMessage(err));
    }
  }

  return (
    <form onSubmit={create} noValidate className="row">
      <Field label="رقم مستخدم جديد" inputMode="numeric" dir="ltr" value={id} onChange={(e) => setID(e.target.value)} error={error} />
      <button type="submit">اعمل مفتاح للمستخدم</button>
      {failure && <Alert>{failure}</Alert>}
    </form>
  );
}

function Deposit({ admin, user, openInvestor }: { admin: string; user: string; openInvestor: () => void }) {
  const [text, setText] = useState("500");
  const [error, setError] = useState("");
  const [failure, setFailure] = useState("");
  const [done, setDone] = useState<number>();
  const [busy, setBusy] = useState(false);
  const attempt = attemptFor(`deposit:${user}`);
  const sending = useRef(false);

  async function add(e: FormEvent) {
    e.preventDefault();
    const amount = parsePiastres(text);
    if (amount === null) return setError("اكتب مبلغ أكبر من صفر، بخانتين عشريتين بالكتير.");
    if (sending.current) return;
    sending.current = true;
    setBusy(true);
    setError("");
    setFailure("");
    setDone(undefined);
    const body = { user_id: Number(user), amount_piastres: amount };
    try {
      await api("/v1/admin/deposits", { token: admin, method: "POST", body, idempotencyKey: attempt.keyFor(body) });
      attempt.done();
      setDone(amount);
    } catch (err) {
      setFailure(errorMessage(err));
    } finally {
      sending.current = false;
      setBusy(false);
    }
  }

  return (
    <form onSubmit={add} noValidate className="row">
      <Field label={`مبلغ الإيداع للمستخدم ${user}`} inputMode="decimal" dir="ltr" value={text} onChange={(e) => setText(e.target.value)} error={error} />
      <button type="submit" className="primary" disabled={busy}>{failure ? "حاول تاني" : "ضيف الإيداع"}</button>
      {failure && <Alert>{failure}</Alert>}
      <div aria-live="polite">
        {done !== undefined && (
          <p className="receipt">
            <span aria-hidden="true">✓ </span>اتضاف <Money n={done} />.{" "}
            <button type="button" className="link" onClick={openInvestor}>روح لشاشة المستثمر</button>
          </p>
        )}
      </div>
    </form>
  );
}

function Watch({ admin }: { admin: string }) {
  const load = useCallback(async () => {
    const [halts, batches] = await Promise.all([
      api<Halt[] | null>("/v1/admin/halts", { token: admin }),
      api<Batch[]>("/v1/admin/demo/batches", { token: admin }),
    ]);
    return { halts: halts ?? [], batches };
  }, [admin]);
  const { data, error, refresh } = usePoll(load);

  if (!data) return error ? <Alert>{error}</Alert> : <p>بنجيب الدفعات…</p>;
  return (
    <>
      {error && <Alert>{error}</Alert>}
      <section aria-labelledby="halts">
        <h2 id="halts">الأصول الموقوفة</h2>
        {data.halts.length === 0 && <p className="hint">كل الأصول شغالة.</p>}
        {data.halts.map((h) => (
          <HaltRow key={h.id} admin={admin} halt={h} resolved={() => void refresh()} />
        ))}
      </section>
      <section aria-labelledby="batches">
        <h2 id="batches">الدفعات</h2>
        {data.batches.length === 0 && <p className="hint">مفيش دفعات لسه. ابعت طلب واستنى ٥ ثواني.</p>}
        {data.batches.map((b) => (
          <BatchCard key={b.id} batch={b} />
        ))}
      </section>
    </>
  );
}

function HaltRow({ admin, halt, resolved }: { admin: string; halt: Halt; resolved: () => void }) {
  const [note, setNote] = useState("");
  const [failure, setFailure] = useState("");

  async function resolve(e: FormEvent) {
    e.preventDefault();
    try {
      await api(`/v1/admin/halts/${encodeURIComponent(halt.asset)}/resolve`, { token: admin, method: "POST", body: { note } });
      resolved();
    } catch (err) {
      setFailure(errorMessage(err));
    }
  }

  return (
    <form onSubmit={resolve} noValidate className="row">
      <p className="problem-text"><span aria-hidden="true">✕ </span>موقوف: <Ltr>{halt.asset}</Ltr></p>
      <Field label="ملاحظة رفع الإيقاف" value={note} onChange={(e) => setNote(e.target.value)} />
      <button type="submit" disabled={!note.trim()}>ارفع الإيقاف</button>
      {failure && <Alert>{failure}</Alert>}
    </form>
  );
}

const batchStatus: Record<Batch["status"], string> = {
  open: "بتتجهز",
  sent: "مستنية السمسار",
  settled: "اتسوّت",
  failed: "فشلت",
};

const Amount = ({ asset, n }: { asset: string; n: number }) => (asset === "EGP" ? <Money n={n} /> : <Shares n={n} />);

const owner = (l: Line) => (l.owner_type === "user" ? `مستخدم ${l.user_id}` : l.owner_type === "house" ? "حساب البيت" : "السمسار");

function BatchCard({ batch: b }: { batch: Batch }) {
  const assets = [...new Set(b.lines.map((l) => l.asset))];
  // A check shown to the viewer, in BigInt so it stays exact.
  const total = (asset: string) => Number(b.lines.reduce((sum, l) => (l.asset === asset ? sum + BigInt(l.amount) : sum), 0n));
  return (
    <article className="batch">
      <h3>
        دفعة رقم <Ltr>{b.id}</Ltr> على <Ltr>{b.ticker}</Ltr>: {batchStatus[b.status]}
      </h3>
      <dl>
        <dt>طلبات</dt>
        <dd><Ltr>{b.orders.length}</Ltr></dd>
        <dt>مطلوب شراؤه (تقدير بهامش)</dt>
        <dd><Shares n={b.buy_units} /></dd>
        <dt>معروض للبيع</dt>
        <dd><Shares n={b.sell_units} /></dd>
        <dt>السعر المرجعي</dt>
        <dd><Money n={b.ref_price} /></dd>
        <dt>السمسار</dt>
        <dd>
          {b.broker_order ? (
            <>
              {b.broker_order.side === "buy" ? "أمر شراء" : "أمر بيع"} <Ltr>{b.broker_order.whole_shares}</Ltr> سهم صحيح
              {b.executions.map((e, i) => (
                <div key={i}>نفّذ <Shares n={e.units} /> بمبلغ <Money n={e.cost} /></div>
              ))}
            </>
          ) : (
            "مااتبعتلوش حاجة: اتقاصّت جوه"
          )}
        </dd>
      </dl>
      {b.lines.length > 0 && (
        <details>
          <summary>قيد التسوية</summary>
          <p className="hint">حساب السمسار في الدفتر بيمثل العالم الخارجي، فإشارته عكس اللي دخل عندنا.</p>
          <div className="scroll">
            <table>
              <thead>
                <tr><th scope="col">الحساب</th><th scope="col">الأصل</th><th scope="col">التغيير</th></tr>
              </thead>
              <tbody>
                {b.lines.map((l, i) => (
                  <tr key={i}>
                    <td>{owner(l)}</td>
                    <td><Ltr>{l.asset}</Ltr></td>
                    <td><Amount asset={l.asset} n={l.amount} /></td>
                  </tr>
                ))}
              </tbody>
              <tfoot>
                {assets.map((a) => (
                  <tr key={a}>
                    <th scope="row">المجموع</th>
                    <td><Ltr>{a}</Ltr></td>
                    <td><Amount asset={a} n={total(a)} /> {total(a) === 0 ? "✓" : "✕"}</td>
                  </tr>
                ))}
              </tfoot>
            </table>
          </div>
        </details>
      )}
    </article>
  );
}
