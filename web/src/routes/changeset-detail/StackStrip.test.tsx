import "@testing-library/jest-dom/vitest";

import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { ChangesetStack } from "../../api/types";
import { StackStrip } from "./StackStrip";
import { buildStackViewModel } from "./stackTree";
import { changeset, stackFixture } from "../changesetDetailTestHelpers";

vi.mock("@tanstack/react-router", () => ({
  Link: ({
    children,
    params,
    to,
    ...rest
  }: {
    children?: React.ReactNode;
    params?: Record<string, string>;
    to?: string;
    [key: string]: unknown;
  }) => {
    const href =
      to === "/cs/$id" && params?.id ? `/cs/${params.id}` : (to ?? "#");
    return (
      <a href={href} {...rest}>
        {children}
      </a>
    );
  }
}));

afterEach(() => {
  cleanup();
});

function linearStack(count: number): ChangesetStack {
  const entries = Array.from({ length: count }, (_, idx) => {
    const id = `cs_layer_${idx + 1}`;
    const parentId = idx > 0 ? `cs_layer_${idx}` : undefined;
    return {
      changeset: changeset(id, `Layer ${idx + 1} title`, {
        parentChangesetId: parentId,
        status: idx === 0 ? "submitted" : "draft"
      }),
      changesetId: id,
      depth: String(idx),
      displayOrder: String(idx + 1),
      parentChangesetId: parentId,
      siblingOrder: "1",
      stackId: "stk_linear",
      state: idx === 0 ? "submitted" : "draft"
    };
  });
  return {
    id: "stk_linear",
    status: "open",
    entries
  };
}

describe("buildStackViewModel", () => {
  it("returns null for empty or single-entry stacks", () => {
    expect(buildStackViewModel(undefined, "cs_1")).toBeNull();
    expect(buildStackViewModel({ id: "stk_1", entries: [] }, "cs_1")).toBeNull();
    expect(
      buildStackViewModel(
        {
          id: "stk_1",
          entries: [
            {
              changeset: changeset("cs_1", "Only layer"),
              changesetId: "cs_1",
              depth: "0",
              displayOrder: "1"
            }
          ]
        },
        "cs_1"
      )
    ).toBeNull();
  });

  it("computes linear order, current position, parent/child pointers, and summary counts", () => {
    const model = buildStackViewModel(linearStack(3), "cs_layer_2");
    expect(model).not.toBeNull();
    expect(model?.currentIndex).toBe(2);
    expect(model?.isBranching).toBe(false);
    expect(model?.parentRow?.id).toBe("cs_layer_1");
    expect(model?.childRows.map((r) => r.id)).toEqual(["cs_layer_3"]);
    expect(model?.submittedCount).toBe(1);
    expect(model?.draftCount).toBe(2);
  });

  it("detects branching stacks, multiple child branches, and needs-restack entries", () => {
    const model = buildStackViewModel(stackFixture(), "cs_root");
    expect(model).not.toBeNull();
    expect(model?.isBranching).toBe(true);
    expect(model?.currentIndex).toBe(1);
    expect(model?.parentRow).toBeNull();
    expect(model?.childRows.map((r) => r.id)).toEqual(["cs_child", "cs_sibling"]);
    expect(model?.needsRestackCount).toBe(1);
  });
});

describe("StackStrip", () => {
  it("renders nothing for single-entry stacks", () => {
    const { container } = render(
      <StackStrip
        currentChangesetId="cs_1"
        stack={{
          id: "stk_1",
          entries: [{ changeset: changeset("cs_1", "Solo"), changesetId: "cs_1" }]
        }}
      />
    );
    expect(container).toBeEmptyDOMElement();
  });

  it("renders compact summary, Prev/Next direct links, and all layers with current highlight", () => {
    render(
      <StackStrip
        currentChangesetId="cs_child"
        stack={stackFixture()}
      />
    );

    const strip = screen.getByTestId("stack-strip");
    expect(within(strip).getByText("Stack")).toBeInTheDocument();
    expect(within(strip).getByText("2 of 4")).toBeInTheDocument();
    expect(within(strip).getByText("1 needs restack")).toBeInTheDocument();

    // Direct Prev (Base) and Next links for cs_child -> parent cs_root, single child cs_grandchild.
    const baseLink = within(strip).getByRole("link", {
      name: "Base changeset: introduce parser"
    });
    expect(baseLink).toHaveAttribute("href", "/cs/root");

    const nextLink = within(strip).getByRole("link", {
      name: "Next changeset: update tests for API behavior"
    });
    expect(nextLink).toHaveAttribute("href", "/cs/grandchild");

    // All 4 stack rows exist in the ordered list, with current row marked aria-current="page".
    const list = within(strip).getByRole("list", { name: "Changeset stack" });
    const items = within(list).getAllByRole("listitem");
    expect(items).toHaveLength(4);

    const currentItem = items[1];
    expect(within(currentItem).getByText("use parser in payment API")).toBeInTheDocument();
    expect(currentItem.querySelector("[aria-current='page']")).not.toBeNull();
    expect(within(currentItem).getByText("Needs restack")).toBeInTheDocument();

    // Sibling / other rows link directly to their /cs/$id routes.
    expect(within(items[0]).getByRole("link")).toHaveAttribute("href", "/cs/root");
    expect(within(items[2]).getByRole("link")).toHaveAttribute("href", "/cs/grandchild");
    expect(within(items[3]).getByRole("link")).toHaveAttribute("href", "/cs/sibling");
  });

  it("shows a branches button on branching parents that expands the stack list", () => {
    render(
      <StackStrip
        currentChangesetId="cs_root"
        stack={stackFixture()}
      />
    );

    const strip = screen.getByTestId("stack-strip");
    const listContainer = strip.querySelector("ol")?.parentElement;
    // Small stack (4 entries) starts collapsed on mobile (hidden) and expanded on desktop (lg:block).
    expect(listContainer).toHaveClass("hidden", "lg:block");

    const branchesButton = within(strip).getByRole("button", {
      name: "Show 2 child branches"
    });
    fireEvent.click(branchesButton);

    expect(listContainer).toHaveClass("block");
    expect(listContainer).not.toHaveClass("hidden");
  });

  it("starts collapsed on all viewports for deep stacks (>5 layers) and toggles open on click", () => {
    render(
      <StackStrip
        currentChangesetId="cs_layer_4"
        stack={linearStack(7)}
      />
    );

    const strip = screen.getByTestId("stack-strip");
    const list = within(strip).getByRole("list", { name: "Changeset stack" });
    expect(list).toHaveClass("max-h-72", "overflow-y-auto");
    expect(list.parentElement).toHaveClass("hidden");
    expect(list.parentElement).not.toHaveClass("lg:block");

    const toggleButton = within(strip).getByRole("button", { name: /Stack/i });
    fireEvent.click(toggleButton);
    expect(list.parentElement).toHaveClass("block");
    expect(toggleButton).toHaveAttribute("aria-expanded", "true");

    fireEvent.click(toggleButton);
    expect(list.parentElement).toHaveClass("hidden");
    expect(toggleButton).toHaveAttribute("aria-expanded", "false");
  });
});
