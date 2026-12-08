export class ApiError extends Error {
  constructor(
    readonly status: number,
    message: string,
  ) {
    super(message);
  }
}

type Options = { token: string; method?: "GET" | "POST"; body?: unknown; idempotencyKey?: string };

export async function api<T>(path: string, { token, method = "GET", body, idempotencyKey }: Options): Promise<T> {
  const headers: Record<string, string> = { Authorization: `Bearer ${token}` };
  if (idempotencyKey) headers["Idempotency-Key"] = idempotencyKey;
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const res = await fetch(path, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await res.text();
  if (!res.ok) throw new ApiError(res.status, text.trim());
  return (text ? JSON.parse(text) : undefined) as T;
}

// Each message says what happened and what to do next.
export function errorMessage(err: unknown, side: "buy" | "sell" = "buy"): string {
  if (!(err instanceof ApiError)) {
    return "مش عارفين الطلب وصل ولا لأ. ابعته تاني بنفس البيانات ومش هيتنفذ مرتين. لو غيّرت البيانات أو حدّثت الصفحة، راجع الأول إنه ماوصلش.";
  }
  switch (err.status) {
    case 401:
      return "المفتاح مش شغال. اعمل مفتاح جديد من \"ورا الكواليس\".";
    case 403:
      return "مفتاح الإدارة غلط. الصقه تاني.";
    case 404:
      return "مش موجود. حدّث الصفحة وحاول تاني.";
    case 409:
      return "الطلب ده اتبعت قبل كده ببيانات مختلفة. ابدأ طلب جديد.";
    case 422:
      return err.message.includes("ticker")
        ? "السهم ده مش موجود. اختار من القايمة."
        : side === "sell"
          ? "أسهمك المتاحة مش كفاية. قلل الكمية."
          : "رصيدك المتاح مش كفاية. قلل المبلغ أو ضيف إيداع.";
    case 400:
      return "فيه بيانات ناقصة أو غلط. راجعها وحاول تاني.";
    default:
      return "حصلت مشكلة عندنا. حاول تاني بعد شوية.";
  }
}
