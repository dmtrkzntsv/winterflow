import { render, screen } from "@testing-library/react";
import { expect, it } from "vitest";
import { ResizableHandle, ResizablePanel, ResizablePanelGroup } from "./resizable";

function group(orientation: "horizontal" | "vertical") {
  render(
    <ResizablePanelGroup orientation={orientation} data-testid="group">
      <ResizablePanel>One</ResizablePanel>
      <ResizableHandle withHandle />
      <ResizablePanel>Two</ResizablePanel>
    </ResizablePanelGroup>,
  );
  return { group: screen.getByTestId("group"), handle: screen.getByRole("separator") };
}

// The handle's styles select on aria-orientation, which the library sets on the
// separator itself: a vertical group is split by a horizontal line.
it.each([
  ["horizontal", "row", "vertical"],
  ["vertical", "column", "horizontal"],
] as const)("lays out a %s group", (orientation, direction, separator) => {
  const { group: el, handle } = group(orientation);
  expect(el).toHaveStyle({ flexDirection: direction });
  expect(handle).toHaveAttribute("aria-orientation", separator);
  expect(handle.className).toContain("aria-[orientation=horizontal]:h-px");
  expect(handle.querySelector("svg")).toBeInTheDocument();
});
