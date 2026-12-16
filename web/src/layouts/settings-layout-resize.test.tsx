import { useState } from "react";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { describe, expect, it, vi } from "vitest";

import { ConfirmDialog } from "@/components/confirm-dialog";
import { SettingsLayout } from "@/layouts/settings-layout";

const viewport = vi.hoisted(() => ({ mobile: false }));

vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => viewport.mobile }));
vi.mock("@/context/use-servers", () => ({
  useServers: () => ({ activeServer: null, activeServerId: null, servers: [], loading: false, loaded: true }),
}));
vi.mock("@/context/use-profile", () => ({
  useProfile: () => ({ profile: { user_id: "u1", name: "Ann", email: "ann@example.test", must_change_password: false } }),
}));

// Page is a settings page with typed state and a confirmation it opens.
function Page() {
  const [text, setText] = useState("");
  const [asking, setAsking] = useState(false);
  return (
    <div>
      <input aria-label="Name" value={text} onChange={(e) => setText(e.target.value)} />
      <button onClick={() => setAsking(true)}>Delete</button>
      <ConfirmDialog open={asking} onOpenChange={setAsking} title="Really delete?" confirmLabel="Delete" onConfirm={() => setAsking(false)} />
    </div>
  );
}

const tree = () => (
  <MemoryRouter initialEntries={["/settings/members"]}>
    <Routes>
      <Route path="/settings" element={<SettingsLayout />}>
        <Route path="members" element={<Page />} />
      </Route>
    </Routes>
  </MemoryRouter>
);

describe("SettingsLayout across the phone breakpoint", () => {
  it.each([false, true])("keeps the page, its typed values and an open dialog (from phone: %s)", async (fromPhone) => {
    viewport.mobile = fromPhone;
    const user = userEvent.setup();
    const view = render(tree());
    await user.type(screen.getByLabelText("Name"), "kept");
    await user.click(screen.getByRole("button", { name: "Delete" }));
    expect(screen.getByRole("alertdialog")).toBeInTheDocument();

    viewport.mobile = !fromPhone;
    view.rerender(tree());
    expect(screen.getByLabelText("Name")).toHaveValue("kept");
    expect(screen.getByRole("alertdialog")).toBeInTheDocument();
    // The layout itself followed the width.
    if (fromPhone) expect(screen.getByRole("navigation", { name: "Settings", hidden: true })).toBeInTheDocument();
    else expect(screen.getByRole("link", { name: "Settings", hidden: true })).toHaveAttribute("href", "/settings");
  });
});
