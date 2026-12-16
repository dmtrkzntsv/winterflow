// oneAtATime makes read run one call at a time: an ask while a call runs
// makes one more call after it, however many asks came (never none: the
// call under way may have begun before the change the ask is about). The
// returned ask resolves once a call begun after it has ended. read keeps
// its own errors; a rejection is dropped here.
export function oneAtATime(read: () => Promise<void>): () => Promise<void> {
  let running: Promise<void> | null = null;
  let queued: Promise<void> | null = null;
  const start = (): Promise<void> => {
    const p: Promise<void> = read()
      .catch(() => undefined)
      .finally(() => {
        if (running === p) running = null;
      });
    running = p;
    return p;
  };
  return () => {
    if (!running) return start();
    queued ??= running.then(() => {
      queued = null;
      // A call begun meanwhile began after the asks: it will do.
      return running ?? start();
    });
    return queued;
  };
}
