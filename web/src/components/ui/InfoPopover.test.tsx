import "@testing-library/jest-dom/vitest";

import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { InfoPopover } from "./InfoPopover";

afterEach(cleanup);

describe("InfoPopover", () => {
  it("wires popovertarget to a native popover panel and toggles via fallback in jsdom", () => {
    render(
      <div>
        <button type="button">Outside</button>
        <InfoPopover label="About Monorepo">
          One unified source tree for every folder in this account.
        </InfoPopover>
      </div>
    );

    const trigger = screen.getByRole("button", { name: "About Monorepo" });
    const panelId = trigger.getAttribute("aria-controls");
    expect(panelId).toBeTruthy();
    expect(trigger).toHaveAttribute("popovertarget", panelId!);
    expect(trigger).toHaveAttribute("aria-expanded", "false");
    expect(trigger).not.toHaveAttribute("aria-haspopup");

    const panel = document.getElementById(panelId!);
    expect(panel).toHaveAttribute("popover", "auto");
    expect(panel).not.toHaveAttribute("data-fallback-open");

    fireEvent.click(trigger);
    expect(trigger).toHaveAttribute("aria-expanded", "true");
    expect(panel).toHaveAttribute("data-fallback-open", "true");

    fireEvent.keyDown(document, { key: "Escape" });
    expect(trigger).toHaveAttribute("aria-expanded", "false");
    expect(panel).not.toHaveAttribute("data-fallback-open");
    expect(document.activeElement).toBe(trigger);

    fireEvent.click(trigger);
    expect(panel).toHaveAttribute("data-fallback-open", "true");

    fireEvent.mouseDown(screen.getByRole("button", { name: "Outside" }));
    expect(trigger).toHaveAttribute("aria-expanded", "false");
    expect(panel).not.toHaveAttribute("data-fallback-open");
  });

  it("renders a fallback anchor for docSection outside RouterProvider", () => {
    render(
      <InfoPopover docSection="concepts" label="About Slices">
        Focused views over an account monorepo.
      </InfoPopover>
    );

    const link = screen.getByRole("link", { name: /Learn more/, hidden: true });
    expect(link).toHaveAttribute("href", "/doc/concepts");
  });
});
