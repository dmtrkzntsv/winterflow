import { act, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { alertStoreCount, useActiveAlerts } from "@/hooks/use-alerts";
import type { ActiveAlert } from "@/lib/alerts";
import { fakeAPI } from "@/test/fake-api";
import { fakeNotifications } from "@/test/notifications";
import { flushPending } from "@/test/flush";

afterEach(() => vi.unstubAllGlobals());

const down: ActiveAlert = {
  rule_id: "r4", target_kind: "app", metric: "down", server_id: "s1", app_id: "a1",
  since: new Date().toISOString(), value: 0, threshold: 0, server_name: "prod-1", app_name: "nextcloud",
};

function Reader({ name, server = "s1" }: { name: string; server?: string }) {
  const { data } = useActiveAlerts(server);
  return <p data-testid={name}>{data.length}</p>;
}


describe("useActiveAlerts", () => {
  it("shares one poller between readers of the same query", async () => {
    const api = fakeAPI({ "/api/v1/alerts/get-active": [down] });
    const sse = fakeNotifications();
    render(
      <sse.Provider>
        <Reader name="banner" />
        <Reader name="card" />
        <Reader name="other" server="s2" />
      </sse.Provider>,
    );
    await vi.waitFor(() => expect(screen.getByTestId("card")).toHaveTextContent("1"));
    expect(screen.getByTestId("banner")).toHaveTextContent("1");
    await flushPending();
    expect(api.calls.map((c) => c.query).sort()).toEqual(["?server_id=s1", "?server_id=s2"]);

    // One notification reaches both readers but reads once per query.
    act(() => sse.emit({ type: "alert", ref: "", payload: {} }));
    await flushPending();
    expect(api.calls.filter((c) => c.query === "?server_id=s1")).toHaveLength(2);
  });

  it("stops polling and forgets the data with its last reader", async () => {
    const api = fakeAPI({ "/api/v1/alerts/get-active": [down] });
    const first = render(<Reader name="a" />);
    await vi.waitFor(() => expect(screen.getByTestId("a")).toHaveTextContent("1"));
    first.unmount();
    const again = render(<Reader name="b" />);
    // Fresh start: no data from the previous mount, and a new read.
    expect(screen.getByTestId("b")).toHaveTextContent("0");
    await vi.waitFor(() => expect(screen.getByTestId("b")).toHaveTextContent("1"));
    expect(api.calls).toHaveLength(2);
    again.unmount();
  });

  it("starts no queued read after its last reader left", async () => {
    const answers: (() => void)[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(
        () =>
          new Promise<Response>((resolve) => {
            answers.push(() => resolve(new Response(JSON.stringify({ success: true, data: [down] }))));
          }),
      ),
    );
    const sse = fakeNotifications();
    const view = render(
      <sse.Provider>
        <Reader name="a" server="s9" />
      </sse.Provider>,
    );
    await vi.waitFor(() => expect(answers).toHaveLength(1));
    act(() => sse.emit({ type: "alert", ref: "", payload: {} })); // waits for the first read
    await flushPending();
    view.unmount();
    answers[0]();
    await flushPending();
    expect(answers).toHaveLength(1);
  });

  it("keeps no store for a query nobody reads any more", async () => {
    fakeAPI({ "/api/v1/alerts/get-active": [down] });
    const view = render(
      <>
        <Reader name="a" server="s7" />
        <Reader name="b" server="s8" />
      </>,
    );
    await vi.waitFor(() => expect(screen.getByTestId("b")).toHaveTextContent("1"));
    expect(alertStoreCount()).toBe(2);
    view.unmount();
    expect(alertStoreCount()).toBe(0);
  });
});
