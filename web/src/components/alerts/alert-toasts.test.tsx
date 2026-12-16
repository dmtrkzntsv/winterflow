import { act, render } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import { AlertToasts } from "@/components/alerts/alert-toasts";
import { fakeNotifications } from "@/test/notifications";

const toast = vi.hoisted(() => ({ error: vi.fn(), success: vi.fn(), warning: vi.fn() }));
vi.mock("sonner", () => ({ toast }));

describe("AlertToasts", () => {
  it("toasts fired alerts red and resolved ones green, ignoring other events", () => {
    const sse = fakeNotifications();
    render(
      <sse.Provider>
        <AlertToasts />
      </sse.Provider>,
    );
    act(() => {
      sse.emit({ type: "alert", ref: "", payload: { kind: "fired", title: "🔥 prod-1 · CPU 93% > 90% for 10m" } });
      sse.emit({ type: "alert", ref: "", payload: { kind: "resolved", title: "✅ Resolved · prod-1 · CPU 41%" } });
      sse.emit({ type: "apps_status", ref: "", payload: {} });
    });
    expect(toast.error).toHaveBeenCalledWith("🔥 prod-1 · CPU 93% > 90% for 10m");
    expect(toast.success).toHaveBeenCalledWith("✅ Resolved · prod-1 · CPU 41%");
    expect(toast.error).toHaveBeenCalledTimes(1);
  });

  it("toasts a settings problem by its severity, and its end as resolved", () => {
    const sse = fakeNotifications();
    render(
      <sse.Provider>
        <AlertToasts />
      </sse.Provider>,
    );
    const problem = { rule_id: "", metric: "settings.ingress", server_id: "s1", app_id: "" };
    act(() => {
      sse.emit({ type: "alert", ref: "", payload: { ...problem, kind: "fired", severity: "error", title: "Ingress isn't running." } });
      sse.emit({ type: "alert", ref: "", payload: { ...problem, kind: "fired", severity: "warning", title: "Every address is trusted." } });
      sse.emit({ type: "alert", ref: "", payload: { ...problem, kind: "resolved", severity: "error", title: "Ingress isn't running." } });
    });
    expect(toast.error).toHaveBeenCalledWith("Ingress isn't running.");
    expect(toast.warning).toHaveBeenCalledWith("Every address is trusted.");
    expect(toast.success).toHaveBeenCalledWith("Resolved: Ingress isn't running.");
  });
});
