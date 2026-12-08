// Keys live in sessionStorage only: closing the tab forgets them.
export type Session = { admin: string; keys: Record<string, string>; user: string };

const slot = "kusoor-demo";

export function loadSession(): Session {
  try {
    const saved = JSON.parse(sessionStorage.getItem(slot) ?? "");
    if (typeof saved.admin === "string" && saved.keys) return saved;
  } catch {
    /* nothing saved yet */
  }
  return { admin: "", keys: {}, user: "" };
}

export const saveSession = (s: Session) => sessionStorage.setItem(slot, JSON.stringify(s));
