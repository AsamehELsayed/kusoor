import { describe, expect, it } from "vitest";
import { ApiError, errorMessage } from "./api";
import { createAttempt } from "./idempotency";

describe("idempotencyKey", () => {
  it("stays the same while the data is the same", () => {
    const a = createAttempt();
    expect(a.keyFor({ x: 1 })).toBe(a.keyFor({ x: 1 }));
  });
  it("changes when the data changes, and after a finished attempt", () => {
    const a = createAttempt();
    const first = a.keyFor({ x: 1 });
    const second = a.keyFor({ x: 2 });
    expect(second).not.toBe(first);
    a.done();
    expect(a.keyFor({ x: 2 })).not.toBe(second);
  });
});

describe("ErrorMessage", () => {
  it.each([
    [new ApiError(401, "invalid key"), "المفتاح مش شغال"],
    [new ApiError(403, "forbidden"), "مفتاح الإدارة غلط"],
    [new ApiError(409, "idempotency key already used with different data"), "ببيانات مختلفة"],
    [new ApiError(422, "insufficient balance"), "رصيدك المتاح مش كفاية"],
    [new ApiError(422, "unknown ticker"), "السهم ده مش موجود"],
    [new ApiError(500, "internal error"), "حصلت مشكلة عندنا"],
    [new TypeError("Failed to fetch"), "مش عارفين الطلب وصل ولا لأ"],
  ])("%s", (err, want) => expect(errorMessage(err)).toContain(want));

  it("does not tell a seller to deposit money", () => {
    const text = errorMessage(new ApiError(422, "insufficient balance"), "sell");
    expect(text).toContain("أسهمك المتاحة مش كفاية");
    expect(text).not.toContain("إيداع");
  });
});
