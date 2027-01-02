import { render, screen } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router-dom";
import { expect, it, vi } from "vitest";

import { fullPageRoutes } from "@/routes";
import { connectInstance } from "@/test/instance";

vi.mock("@/context/use-auth", () => ({ useAuth: () => ({ isAuthenticated: true, checked: true }) }));

// An MCP client's consent screen and a secret link are the cloud's.
it.each(["/oauth/authorize?client_id=c1", "/secrets/wfx_abc"])("%s says it is managed in the cloud", async (url) => {
  connectInstance();
  render(<RouterProvider router={createMemoryRouter(fullPageRoutes, { initialEntries: [url] })} />);
  expect(await screen.findByText("This is managed in Winterflow cloud.")).toBeInTheDocument();
  expect(screen.getByRole("link", { name: "Go to Apps" })).toHaveAttribute("href", "/");
});
