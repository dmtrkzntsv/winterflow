// A run's output as plain text: terminal escape sequences (colours, cursor
// moves, titles, links) are dropped, CR LF and a lone CR become a new line,
// and other control characters go. Output arrives in chunks that can end
// inside a sequence, so the unfinished tail is carried to the next chunk.

// MAX_CARRY bounds an unfinished sequence: one longer than this never
// ends (a stray ESC), and is shown as text rather than swallowing what
// follows.
const MAX_CARRY = 256;

/* eslint-disable no-control-regex -- matching control bytes is the point */
// A complete sequence at the start of a string: CSI (ESC [ ... final),
// OSC (ESC ] ... BEL or ESC \), or a two-byte escape (with an optional
// intermediate byte, ESC ( B; never ESC [ or ESC ], which open the
// longer forms).
const CSI = /^\x1b\[[0-?]*[ -/]*[@-~]/;
const OSC = /^\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/;
const SHORT = /^\x1b[ -/]*[0-Z\\^-~]/;
// What a sequence cut short can look like (it may still complete).
const PARTIAL = /^\x1b(?:\[[0-?]*[ -/]*|\][^\x07\x1b]*\x1b?|[ -/]*)$/;
/* eslint-enable no-control-regex */

// stripAnsi strips carry + chunk; carry is the tail of the previous chunk
// (an unfinished sequence or a CR) to pass with the next one ("" at the end).
export function stripAnsi(carry: string, chunk: string): { text: string; carry: string } {
  const s = carry + chunk;
  let out = "";
  let i = 0;
  while (i < s.length) {
    const c = s.charCodeAt(i);
    if (c === 0x1b) {
      const rest = s.slice(i, i + MAX_CARRY + 1);
      const m = CSI.exec(rest) ?? OSC.exec(rest) ?? SHORT.exec(rest);
      if (m) {
        i += m[0].length;
        continue;
      }
      if (PARTIAL.test(rest) && rest.length <= MAX_CARRY) return { text: out, carry: s.slice(i) };
      // Not a sequence (or one that never ends): drop the ESC, keep the rest.
      i++;
      continue;
    }
    if (c === 0x0d) {
      if (i === s.length - 1) return { text: out, carry: "\r" };
      out += "\n";
      i += s.charCodeAt(i + 1) === 0x0a ? 2 : 1;
      continue;
    }
    if ((c < 0x20 && c !== 0x09 && c !== 0x0a) || c === 0x7f) {
      i++;
      continue;
    }
    out += s[i];
    i++;
  }
  return { text: out, carry: "" };
}
