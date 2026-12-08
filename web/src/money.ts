// Text to whole numbers and back, by cutting the text itself. Floats are never
// used: 1.15 * 100 is 114.99999999999999.

function toLatin(text: string): string {
  return text
    .trim()
    .replace(/[٠-٩]/g, (d) => String(d.charCodeAt(0) - 0x0660))
    .replace("٫", ".");
}

// parseFixed returns the value times 10^places, or null when the text is not a
// positive number with at most that many places. Nothing is ever rounded.
function parseFixed(text: string, places: number): number | null {
  const m = /^(\d+)(?:\.(\d+))?$/.exec(toLatin(text));
  if (!m) return null;
  const [, whole, fraction = ""] = m;
  if (fraction.length > places) return null;
  const n = Number(whole + fraction.padEnd(places, "0"));
  return Number.isSafeInteger(n) && n > 0 ? n : null;
}

function formatFixed(n: number, places: number): string {
  const digits = String(Math.abs(n)).padStart(places + 1, "0");
  const whole = digits.slice(0, -places).replace(/\B(?=(\d{3})+$)/g, ",");
  return `${n < 0 ? "-" : ""}${whole}.${digits.slice(-places)}`;
}

export const parsePiastres = (text: string) => parseFixed(text, 2);
export const parseUnits = (text: string) => parseFixed(text, 6);

// Shown amounts carry thousands separators; typed text may not.
export const formatPiastres = (n: number) => formatFixed(n, 2);
export const formatUnits = (n: number) => formatFixed(n, 6);
