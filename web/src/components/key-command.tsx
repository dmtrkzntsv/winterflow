// KeyCommand is the command that makes a recovery key on a server, as the
// server says it: where its program is depends on how it was installed. An
// older agent doesn't say, so both programs are named then.
export function KeyCommand({ command }: { command: string }) {
  if (command) return <Code>{command}</Code>;
  return (
    <>
      <Code>sudo winterflow recovery-key</Code> or <Code>sudo winterflow-agent recovery-key</Code>
    </>
  );
}

function Code({ children }: { children: string }) {
  return <code className="font-mono break-words text-foreground">{children}</code>;
}
