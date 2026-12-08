// The shapes the Go server sends. Money is in piastres and shares are in
// units (one share is 1,000,000 units), always whole numbers.
export type Side = "buy" | "sell";

export type Order = {
  id: number;
  user_id: number;
  side: Side;
  ticker: string;
  amount: number | null;
  qty: number | null;
  status: "open" | "batched" | "filled" | "partially_filled" | "unfilled";
  batch_id: number | null;
  filled_units: number | null;
  cash: number | null;
  batch_status: "open" | "sent" | "settled" | "failed" | null;
  broker_status: "pending" | "sent" | "done" | "rejected" | null;
};

export type Balance = { asset: string; available: number; reserved: number };
export type Price = { ticker: string; price_piastres: number };
export type Halt = { id: number; asset: string; halted_at: string };

export type Line = { owner_type: "user" | "house" | "broker"; user_id: number | null; asset: string; amount: number };

export type Batch = {
  id: number;
  ticker: string;
  status: "open" | "sent" | "settled" | "failed";
  ref_price: number;
  buy_units: number;
  sell_units: number;
  margin_bps: number;
  orders: Order[];
  broker_order: { side: Side; whole_shares: number; status: string } | null;
  executions: { units: number; cost: number }[];
  lines: Line[];
};
