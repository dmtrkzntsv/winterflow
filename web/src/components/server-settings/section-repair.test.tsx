import type { ReactNode } from "react";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { BackupsSettings } from "@/components/server-settings/backups-settings";
import { IngressSettingsSection } from "@/components/server-settings/ingress-settings";
import { MonitoringSettingsSection } from "@/components/server-settings/monitoring-settings";
import { PortsSettings } from "@/components/server-settings/ports-settings";
import type { SectionProps } from "@/components/server-settings/section-state";
import type { Problem } from "@/lib/server-settings";
import { renderSection, settingsAnswer } from "@/test/server-settings";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const problem = (id: string, section: string): Problem => ({ id, section, severity: "warning", message: `Problem ${id}.` });

// Each section with a problem that saving it unchanged clears.
const SECTIONS: { name: "backups" | "monitoring" | "ports" | "ingress"; render: (p: SectionProps) => ReactNode; problem: string }[] = [
  { name: "backups", render: (p) => <BackupsSettings {...p} />, problem: "section.backups" },
  { name: "monitoring", render: (p) => <MonitoringSettingsSection {...p} />, problem: "monitoring.pending" },
  { name: "ports", render: (p) => <PortsSettings {...p} />, problem: "value.ports.low" },
  { name: "ingress", render: (p) => <IngressSettingsSection {...p} />, problem: "ingress.pending" },
];

describe("saving an unchanged section", () => {
  afterEach(() => vi.unstubAllGlobals());

  for (const s of SECTIONS) {
    it(`${s.name}: Save is offered while a save clears ${s.problem}, and sends the section with its base`, async () => {
      const answer = settingsAnswer({ problems: [problem(s.problem, s.name)] });
      const view = renderSection(s.render, { answer });
      const save = await screen.findByRole("button", { name: "Save" });
      await waitFor(() => expect(save).toBeEnabled());
      await userEvent.setup().click(save);
      await waitFor(() => expect(view.saved()).toHaveLength(1));
      expect(view.saved()[0]).toEqual({ server_id: "s1", [s.name]: answer.settings[s.name], bases: { [s.name]: `b-${s.name}` } });
    });

    it(`${s.name}: Save stays off without such a problem`, async () => {
      const other = s.name === "ports" ? "backups" : "ports";
      renderSection(s.render, { answer: settingsAnswer({ problems: [problem("env.unused", "file"), problem(`section.${other}`, other)] }) });
      expect(await screen.findByRole("button", { name: "Save" })).toBeDisabled();
    });

    it(`${s.name}: Save stays off while the file can't be read`, async () => {
      renderSection(s.render, {
        answer: settingsAnswer({ problems: [problem(s.problem, s.name), { ...problem("file.read", "file"), severity: "error" }] }),
      });
      expect(await screen.findByRole("button", { name: "Save" })).toBeDisabled();
    });
  }

  it("offline keeps Save off", async () => {
    renderSection((p) => <PortsSettings {...p} />, { online: false, answer: settingsAnswer({ problems: [problem("section.ports", "ports")] }) });
    expect(await screen.findByRole("button", { name: "Save" })).toBeDisabled();
  });
});
