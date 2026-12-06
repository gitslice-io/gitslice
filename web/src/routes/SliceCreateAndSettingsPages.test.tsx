import "@testing-library/jest-dom/vitest";

import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { RpcError } from "../api/rpcError";
import { validateIncludedPaths } from "../components/slices/SliceDefinitionForm";
import { SliceCreatePage } from "./SliceCreatePage";
import { SliceSettingsPage } from "./SliceSettingsPage";
import {
  apiMock,
  authMock,
  cleanupSlicePagesHooks,
  expectHealthy,
  flushAsync,
  makeSlicePagesApi,
  renderSliceRoute,
  resetSlicePagesHooks,
  routerMock,
  selectionMock
} from "./slicePagesTestHelpers";

vi.mock("../api/useApi", async () => {
  const { apiMock } = await import("./slicePagesTestHelpers");
  return { useApi: () => apiMock.current };
});

vi.mock("@clerk/tanstack-react-start", async () => {
  const { authMock } = await import("./slicePagesTestHelpers");
  return { useAuth: () => authMock.current };
});

vi.mock("@tanstack/react-router", async () => {
  const { makeRouterLink, routerMock } = await import("./slicePagesTestHelpers");
  return {
    Link: makeRouterLink,
    useNavigate: () => routerMock.navigate,
    useParams: () => routerMock.params,
    useRouter: () => ({ history: { back: routerMock.back, push: routerMock.push } }),
    useSearch: () => routerMock.search
  };
});

vi.mock("../state/selection", async () => {
  const { selectionMock } = await import("./slicePagesTestHelpers");
  return { useSelection: () => selectionMock.current };
});

describe("slice creation and settings route pages", () => {
  let consoleError: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    consoleError = resetSlicePagesHooks();
  });

  afterEach(() => {
    cleanupSlicePagesHooks(consoleError);
  });

  it("creates a slice in an organization the viewer administers", async () => {
    selectionMock.current = {
      ...selectionMock.current,
      accounts: ["nic", "gitslice", "acme"],
      memberships: [
        ...selectionMock.current.memberships,
        { account: "gitslice", kind: "organization", role: "owner" },
        { account: "acme", kind: "organization", role: "reader" }
      ]
    };
    routerMock.search = { account: "gitslice" };
    renderSliceRoute(<SliceCreatePage />);
    await flushAsync();
    const select = screen.getByRole("combobox");
    expect(select).toHaveValue("gitslice");
    // Only accounts you own or administer are offered.
    expect(within(select).getAllByRole("option").map((o) => o.getAttribute("value"))).toEqual(["nic", "gitslice"]);
  });

  it("renders the slice settings page", async () => {
    authMock.current = { isLoaded: true, isSignedIn: true };
    renderSliceRoute(<SliceSettingsPage />);
    await waitFor(() => expect(apiMock.current.resolveSlice).toHaveBeenCalled());
    await flushAsync();
    expectHealthy(consoleError);
  });

  it("renders links to file-backed config and updates visibility from settings", async () => {
    authMock.current = { isLoaded: true, isSignedIn: true };
    const api = makeSlicePagesApi();
    const slice = {
      id: "slice_nic_billing",
      ref: { account: "nic", slice: "billing" },
      definition: {
        sliceId: "slice_nic_billing",
        version: "2",
        includedPaths: ["/nic/billing", "/nic/shared"],
        visibility: "private",
        requiredApprovals: 0
      },
      definitionHash: "sha256:abc"
    };
    api.resolveSlice = vi.fn().mockResolvedValue(slice);
    api.updateSliceDefinition = vi.fn().mockResolvedValue({
      ...slice.definition,
      visibility: "public"
    });
    api.getSliceGitMirror = vi.fn().mockResolvedValue({
      slice: { account: "nic", slice: "billing" },
      url: "https://github.com/nic/billing.git",
      branch: "main",
      mode: "push",
      lastPushedCommit: "abcdef1234567890"
    });
    api.pushSliceGitMirror = vi.fn().mockResolvedValue({
      slice: { account: "nic", slice: "billing" },
      url: "https://github.com/nic/billing.git",
      branch: "main",
      mode: "push",
      pending: true
    });
    apiMock.current = api;

    renderSliceRoute(<SliceSettingsPage />);

    // Links directly to the account-root slice manifest and folder policy files.
    expect(await screen.findByText("/nic/.gitslice/slices/billing.yaml")).toBeInTheDocument();
    expect(screen.getByText("/nic/.gitslice/merge.yaml")).toBeInTheDocument();
    expect(screen.getByText("/nic/.gitslice/automations.yaml")).toBeInTheDocument();
    expect(screen.getByText("/nic/.gitslice/owners.yaml")).toBeInTheDocument();

    // Displays read-only Git mirror status and Push now without rendering a config form.
    expect(await screen.findByText(/https:\/\/github\.com\/nic\/billing\.git/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Push now" }));
    await waitFor(() =>
      expect(api.pushSliceGitMirror).toHaveBeenCalledWith({
        slice: { account: "nic", slice: "billing" }
      })
    );

    // Visibility can still be updated via the control plane.
    fireEvent.change(screen.getByLabelText("Visibility"), { target: { value: "public" } });
    fireEvent.click(screen.getByRole("button", { name: "Save visibility" }));
    await waitFor(() =>
      expect(api.updateSliceDefinition).toHaveBeenCalledWith({
        definition: {
          ...slice.definition,
          visibility: "public"
        },
        expectedDefinitionHash: "sha256:abc",
        sliceId: "slice_nic_billing"
      })
    );
  });

  it("renders the new slice page", async () => {
    renderSliceRoute(<SliceCreatePage />);
    await flushAsync();
    expectHealthy(consoleError);
  });

  it("marks non-existent included paths as New dir and creates the slice directly", async () => {
    selectionMock.current = {
      ...selectionMock.current,
      accounts: ["nic", "gitslice"],
      memberships: [
        ...selectionMock.current.memberships,
        { account: "gitslice", kind: "organization", role: "owner" }
      ]
    };
    routerMock.search = { account: "gitslice" };
    const api = makeSlicePagesApi();
    api.resolvePath = vi.fn().mockImplementation(async ({ path }: { path: string }) => {
      if (path === "/gitslice/existing") {
        return { entry: { kind: "ENTRY_KIND_DIRECTORY", path } };
      }
      throw new RpcError(404, { code: "not_found", message: "path not found" });
    });
    api.createSlice = vi.fn().mockResolvedValue({
      id: "slice_glassbox",
      ref: { account: "gitslice", slice: "glassbox" }
    });
    apiMock.current = api;

    renderSliceRoute(<SliceCreatePage />);

    fireEvent.change(screen.getByLabelText(/Slice name/), { target: { value: "glassbox" } });

    const addInput = screen.getByLabelText(/Add path/);
    fireEvent.change(addInput, { target: { value: "/gitslice/glassbox" } });
    // Even before clicking Add path, the draft indicates it's a new directory.
    expect(await screen.findByText(/does not exist yet and will be created as a new directory/)).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Add path" }));
    expect(await screen.findByRole("status")).toHaveTextContent("New directory will be created: /gitslice/glassbox");
    expect(screen.getByText("New dir")).toBeInTheDocument();

    // Adding an existing path distinguishes it from the new directory.
    fireEvent.change(addInput, { target: { value: "/gitslice/existing" } });
    fireEvent.click(screen.getByRole("button", { name: "Add path" }));
    expect(await screen.findByText("Existing dir")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Create slice" }));
    await waitFor(() =>
      expect(api.createSlice).toHaveBeenCalledWith({
        includedPaths: ["/gitslice/glassbox", "/gitslice/existing"],
        ref: { account: "gitslice", slice: "glassbox" },
        visibility: "private"
      })
    );
    await waitFor(() =>
      expect(routerMock.navigate).toHaveBeenCalledWith({
        params: { account: "gitslice", slice: "glassbox" },
        to: "/slices/$account/$slice"
      })
    );
  });

  it("rejects the account root and account-root .gitslice paths for custom slices", () => {
    expect(validateIncludedPaths(["/gitslice"]).errors).toEqual([
      "/gitslice must include a folder under /gitslice (the account root is reserved for the home slice)."
    ]);
    expect(validateIncludedPaths(["/gitslice/.gitslice"]).errors).toEqual([
      "/gitslice/.gitslice cannot target account-root .gitslice configuration."
    ]);
    expect(validateIncludedPaths(["/gitslice/.gitslice/slices"]).errors).toEqual([
      "/gitslice/.gitslice/slices cannot target account-root .gitslice configuration."
    ]);
    expect(validateIncludedPaths(["/gitslice/src"]).errors).toEqual([]);
  });
});
