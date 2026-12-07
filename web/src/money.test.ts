import { describe, expect, it } from "vitest";
import { formatPiastres, formatUnits, parsePiastres, parseUnits } from "./money";

describe("parsePiastres", () => {
  it.each([
    ["200", 20000],
    ["200.5", 20050],
    ["200.50", 20050],
    ["0.01", 1],
    [" 7 ", 700],
    ["1.15", 115], // 1.15 * 100 is 114.99999999999999 with floats
    ["٢٠٠٫٥٠", 20050],
    ["90071992547409.91", Number.MAX_SAFE_INTEGER],
  ])("%s", (text, want) => expect(parsePiastres(text)).toBe(want));

  it.each(["", " ", "0", "0.00", "-5", "+5", "1,000", "1.005", "abc", "1.", ".5", "1e3", "1.2.3", "90071992547409.92"])(
    "refuses %j",
    (text) => expect(parsePiastres(text)).toBeNull(),
  );
});

describe("parseUnits", () => {
  it.each([
    ["1", 1_000_000],
    ["0.000001", 1],
    ["12.476606", 12_476_606],
    ["٠٫٥", 500_000],
  ])("%s", (text, want) => expect(parseUnits(text)).toBe(want));

  it.each(["0", "0.0000001", "-1", "x", "9007199255"])("refuses %j", (text) => expect(parseUnits(text)).toBeNull());
});

describe("formatting", () => {
  it("money keeps two places and groups thousands", () => {
    expect(formatPiastres(0)).toBe("0.00");
    expect(formatPiastres(5)).toBe("0.05");
    expect(formatPiastres(123456789)).toBe("1,234,567.89");
    expect(formatPiastres(-5)).toBe("-0.05");
    expect(formatPiastres(Number.MAX_SAFE_INTEGER)).toBe("90,071,992,547,409.91");
  });
  it("shares keep six places", () => {
    expect(formatUnits(1)).toBe("0.000001");
    expect(formatUnits(12_476_606)).toBe("12.476606");
    expect(formatUnits(-5_000_000)).toBe("-5.000000");
  });
  it("what is shown can be typed back", () => {
    for (const n of [1, 99, 100, 101, 20050]) expect(parsePiastres(formatPiastres(n))).toBe(n);
  });
});
