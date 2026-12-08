import { useCallback, useEffect, useId, useRef, useState, type InputHTMLAttributes, type ReactNode } from "react";
import { errorMessage } from "./api";
import { formatPiastres, formatUnits } from "./money";

// Numbers and tickers read left to right inside Arabic text.
export const Ltr = ({ children }: { children: ReactNode }) => <bdi dir="ltr">{children}</bdi>;
export const Money = ({ n }: { n: number }) => (
  <span className="num">
    <Ltr>{formatPiastres(n)}</Ltr> جنيه
  </span>
);
export const Shares = ({ n }: { n: number }) => (
  <span className="num">
    <Ltr>{formatUnits(n)}</Ltr> سهم
  </span>
);

export function Field({ label, error, hint, ...input }: { label: string; error?: string; hint?: ReactNode } & InputHTMLAttributes<HTMLInputElement>) {
  const id = useId();
  return (
    <div className="field">
      <label htmlFor={id}>{label}</label>
      <input id={id} aria-invalid={error ? true : undefined} aria-describedby={error || hint ? `${id}-note` : undefined} {...input} />
      {(error || hint) && (
        <p id={`${id}-note`} className={error ? "problem-text" : "hint"}>
          {error || hint}
        </p>
      )}
    </div>
  );
}

export const Alert = ({ children }: { children: ReactNode }) => (
  <p role="alert" className="alert">
    <span aria-hidden="true">✕ </span>
    {children}
  </p>
);

// usePoll reads again every two seconds. `load` must be stable (useCallback).
export function usePoll<T>(load: () => Promise<T>) {
  const [data, setData] = useState<T>();
  const [error, setError] = useState("");
  const started = useRef(0);
  const shown = useRef(0);
  const refresh = useCallback(async () => {
    // Any answer newer than the one on screen counts, so a server slower than
    // the interval still gets through, and a late old answer is dropped.
    const mine = ++started.current;
    try {
      const next = await load();
      if (mine > shown.current) {
        shown.current = mine;
        setData(next);
        setError("");
      }
    } catch (err) {
      if (mine > shown.current) setError(err instanceof TypeError ? "السيرفر مش بيرد. اتأكد إنه شغال." : errorMessage(err));
    }
  }, [load]);
  useEffect(() => {
    void refresh();
    const timer = setInterval(() => void refresh(), 2000);
    return () => {
      clearInterval(timer);
      shown.current = started.current; // drop answers still on the way
    };
  }, [refresh]);
  return { data, error, refresh };
}
