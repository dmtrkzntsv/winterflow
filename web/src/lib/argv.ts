// splitArgv splits a typed command line into argv with shell-like quoting
// only, as the Commands tab's free-form line runs without a shell:
// whitespace splits; '...' is literal; "..." is literal but for \" and \;
// outside quotes a backslash takes the next character as it is (a trailing
// one stays a backslash). Nothing is expanded: $VAR, pipes, globs and ~ are
// passed as typed.
export function splitArgv(line: string): { argv: string[] } | { error: string } {
  const argv: string[] = [];
  let cur = "";
  // inToken: a token has begun, even an empty one ("" gives an argument).
  let inToken = false;
  let i = 0;
  while (i < line.length) {
    const c = line[i];
    if (c === " " || c === "\t" || c === "\n" || c === "\r") {
      if (inToken) argv.push(cur);
      cur = "";
      inToken = false;
      i++;
      continue;
    }
    inToken = true;
    if (c === "\\") {
      cur += i + 1 < line.length ? line[i + 1] : "\\";
      i += 2;
      continue;
    }
    if (c === "'") {
      const end = line.indexOf("'", i + 1);
      if (end === -1) return { error: "unclosed quote" };
      cur += line.slice(i + 1, end);
      i = end + 1;
      continue;
    }
    if (c === '"') {
      i++;
      let closed = false;
      while (i < line.length) {
        const d = line[i];
        if (d === '"') {
          closed = true;
          i++;
          break;
        }
        if (d === "\\" && (line[i + 1] === '"' || line[i + 1] === "\\")) {
          cur += line[i + 1];
          i += 2;
          continue;
        }
        cur += d;
        i++;
      }
      if (!closed) return { error: "unclosed quote" };
      continue;
    }
    cur += c;
    i++;
  }
  if (inToken) argv.push(cur);
  return { argv };
}
