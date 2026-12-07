// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { Journey } from "./Journey";
import { OrderForm } from "./OrderForm";
import type { Order } from "./types";
import { usePoll } from "./ui";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const prices = [{ ticker: "COMI", price_piastres: 8015 }];

function stubFetch(...answers: Array<Response | Error>) {
  const fn = vi.fn(async (_url: string, _init?: RequestInit) => {
    const next = answers.shift() ?? new Response(JSON.stringify({ id: 7 }), { status: 202 });
    if (next instanceof Error) throw next;
    return next;
  });
  vi.stubGlobal("fetch", fn);
  return fn;
}

const sentKey = (fn: ReturnType<typeof stubFetch>, i: number) =>
  (fn.mock.calls[i][1]!.headers as Record<string, string>)["Idempotency-Key"];

function fillAndReview(amount: string) {
  fireEvent.change(screen.getByLabelText("المبلغ بالجنيه"), { target: { value: amount } });
  fireEvent.click(screen.getByRole("button", { name: "راجع الطلب" }));
}

describe("OrderForm", () => {
  it("asks for a review, then two quick clicks send one order in piastres", async () => {
    const fetch = stubFetch();
    render(<OrderForm userKey="k" prices={prices} balances={[]} onSent={() => {}} />);
    fillAndReview("200.50");
    expect(fetch).not.toHaveBeenCalled();
    // The review takes focus (and so scrolls into view), but not the confirm
    // button: a held Enter key must not send money.
    expect(document.activeElement).toBe(screen.getByRole("group", { name: "مراجعة الطلب" }));
    const confirm = screen.getByRole("button", { name: "أكد الشراء" });
    await act(async () => {
      fireEvent.click(confirm);
      fireEvent.click(confirm);
    });
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(JSON.parse(fetch.mock.calls[0][1]!.body as string)).toEqual({ side: "buy", ticker: "COMI", amount_piastres: 20050 });
  });

  it("refuses a bad amount without sending, and names the field", () => {
    const fetch = stubFetch();
    render(<OrderForm userKey="k" prices={prices} balances={[]} onSent={() => {}} />);
    fillAndReview("1.005");
    expect(fetch).not.toHaveBeenCalled();
    const input = screen.getByLabelText("المبلغ بالجنيه");
    expect(input.getAttribute("aria-invalid")).toBe("true");
    expect(document.getElementById(input.getAttribute("aria-describedby")!)!.textContent).toContain("اكتب مبلغ");
  });

  it("retries a lost answer with the same key, and can repeat a sent order on purpose", async () => {
    const fetch = stubFetch(new TypeError("Failed to fetch"));
    render(<OrderForm userKey="k" prices={prices} balances={[]} onSent={() => {}} />);
    fillAndReview("10");
    await act(async () => fireEvent.click(screen.getByRole("button", { name: "أكد الشراء" })));
    expect(screen.getByRole("alert").textContent).toContain("مش عارفين الطلب وصل ولا لأ");
    await act(async () => fireEvent.click(screen.getByRole("button", { name: "حاول تاني" })));
    expect(sentKey(fetch, 1)).toBe(sentKey(fetch, 0));
    await act(async () => fireEvent.click(screen.getByRole("button", { name: "ابعت نفس الطلب تاني" })));
    expect(sentKey(fetch, 2)).toBe(sentKey(fetch, 0));
    // A new order is a new key.
    fillAndReview("10");
    await act(async () => fireEvent.click(screen.getByRole("button", { name: "أكد الشراء" })));
    expect(sentKey(fetch, 3)).not.toBe(sentKey(fetch, 0));
  });

  it("keeps the key when the form is closed and opened again after a lost answer", async () => {
    const fetch = stubFetch(new TypeError("Failed to fetch"));
    const form = () => render(<OrderForm userKey="leaves" prices={prices} balances={[]} onSent={() => {}} />);
    const send = async () => {
      fillAndReview("10");
      await act(async () => fireEvent.click(screen.getByRole("button", { name: "أكد الشراء" })));
    };
    form();
    await send();
    cleanup(); // the user looked at the other screen
    form();
    await send();
    expect(sentKey(fetch, 1)).toBe(sentKey(fetch, 0));
  });

  it("sells in units", async () => {
    const fetch = stubFetch();
    render(<OrderForm userKey="k" prices={prices} balances={[{ asset: "COMI", available: 2_000_000, reserved: 0 }]} onSent={() => {}} />);
    fireEvent.click(screen.getByLabelText("بيع"));
    fireEvent.change(screen.getByLabelText("الكمية بالسهم"), { target: { value: "1.5" } });
    fireEvent.click(screen.getByRole("button", { name: "راجع الطلب" }));
    await act(async () => fireEvent.click(screen.getByRole("button", { name: "أكد البيع" })));
    expect(JSON.parse(fetch.mock.calls[0][1]!.body as string)).toEqual({ side: "sell", ticker: "COMI", qty_units: 1_500_000 });
  });
});

const order: Order = {
  id: 1, user_id: 1, side: "buy", ticker: "COMI", amount: 20000, qty: null, status: "open",
  batch_id: null, filled_units: null, cash: null, batch_status: null, broker_status: null,
};

describe("usePoll", () => {
  it("still shows answers when each one takes longer than the interval", async () => {
    vi.useFakeTimers();
    let calls = 0;
    const load = () => new Promise<number>((done) => setTimeout(done, 3000, ++calls));
    const Probe = () => <p>{usePoll(load).data ?? "nothing"}</p>;
    render(<Probe />);
    await act(async () => vi.advanceTimersByTimeAsync(5100));
    expect(screen.getByRole("paragraph").textContent).not.toBe("nothing");
    vi.useRealTimers();
  });
});

describe("Journey", () => {
  const read = (o: Partial<Order>) => {
    cleanup();
    render(<Journey order={{ ...order, ...o }} />);
    return screen.getByRole("list").textContent!;
  };
  it("says in words where the order is, not by circles alone", () => {
    expect(read({})).toContain("اتجمع في دفعة: لسه");
    expect(read({ status: "batched", batch_status: "sent", broker_status: "pending" })).toContain("عند السمسار: دلوقتي");
    expect(read({ status: "filled", batch_status: "settled", broker_status: "done" })).toContain("اتنفذ: تم");
    expect(read({ status: "filled", batch_status: "settled", broker_status: null })).toContain("اتقاصّ جوه: تم");
    expect(read({ status: "unfilled", batch_status: "failed", broker_status: "rejected" })).toContain("السمسار رفض: مشكلة");
  });
});
