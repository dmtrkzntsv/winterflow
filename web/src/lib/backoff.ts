const FIRST_MS = 1_000;
const LAST_MS = 30_000;

// backoffMs is the wait before try n (from 0): 1 s doubling up to 30 s.
export const backoffMs = (n: number) => Math.min(FIRST_MS * 2 ** Math.min(n, 10), LAST_MS);
