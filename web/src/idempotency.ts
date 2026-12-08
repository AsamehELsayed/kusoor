// One key per attempt: the same data keeps the same key, so a retry after a
// lost answer cannot make a second order. New data, or a finished attempt,
// gets a new key.
export function createAttempt() {
  let data = "";
  let key = "";
  return {
    keyFor(body: unknown): string {
      const next = JSON.stringify(body);
      if (next !== data || !key) {
        data = next;
        key = crypto.randomUUID();
      }
      return key;
    },
    done() {
      key = "";
    },
  };
}

const kept = new Map<string, ReturnType<typeof createAttempt>>();

// attemptFor returns the same attempt for the same form and owner, even after
// the form was closed, so a retry later still carries the first key. A page
// reload forgets it.
export function attemptFor(owner: string) {
  let a = kept.get(owner);
  if (!a) kept.set(owner, (a = createAttempt()));
  return a;
}
