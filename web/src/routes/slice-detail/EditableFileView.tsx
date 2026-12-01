import { useEffect, useState } from "react";

import type { SliceRef } from "../../api/types";

import {
  InlineRenameForm,
  pendingWriteForPath,
  validateEntryName,
  parentRepositoryPath,
  repositoryPathName,
  type PendingEdit
} from "../../components/source/SliceEditing";
import { ActionMenu, type ActionMenuItem } from "../../components/source/ActionMenu";
import {
  ImageViewer,
  imageMimeTypeFromPath
} from "../../components/source/ImageViewer";
import { BinaryViewer } from "../../components/source/BinaryViewer";
import { SourceCodeViewer, type BlameControl } from "../../components/source/SourceCodeViewer";
import { binaryKindFromPath } from "../../components/source/sourceUtils";
import { SlicePanel } from "../../components/slices/SlicePageParts";
import { Button, buttonClassName } from "../../components/ui/Button";
import { CopyButton } from "../../components/ui/CopyButton";
import { useMobileDetailsClass } from "../../components/MobileDetails";
import { cn } from "../../lib/cn";
import { shortHash } from "../../lib/objectId";
import { readerHref } from "../../lib/readerRoutes";
import { toSliceRouteParams } from "../../lib/sliceRoutes";
import { copyMoveMenuItems, useCopyMove } from "./CopyMove";
import { canModifyPath, joinRepositoryPath } from "./DirectoryHeader";

const TOP_LEVEL_SLICE_FOLDER_TITLE =
  "Top-level slice folders are managed in the slice definition (Settings).";

interface EditableFileViewProps {
  // Pinned commit (?at=), preserved in the reader link.
  at?: string;
  // Blame's state, kept in the page's address so it survives a visit to a
  // commit's changeset and back.
  blame?: BlameControl;
  commitId: string;
  fileContent: string;
  fileData: string;
  includedPaths: string[];
  onOpenHistory(): void;
  onOpenPolicy?(): void;
  onOpenReader?(): void;
  onSelectPath?(path: string): void;
  onStageEdit?: (edit: PendingEdit) => void;
  pendingEdits: PendingEdit[];
  selectedPath: string;
  sliceRef?: SliceRef;
}

export function EditableFileView({
  at,
  blame,
  commitId,
  fileContent,
  fileData,
  includedPaths,
  onOpenHistory,
  onOpenPolicy,
  onOpenReader,
  onSelectPath,
  onStageEdit,
  pendingEdits,
  selectedPath,
  sliceRef
}: EditableFileViewProps) {
  const pendingWrite = pendingWriteForPath(pendingEdits, selectedPath);
  const displayedContent = pendingWrite?.content ?? fileContent;
  const isImage = Boolean(imageMimeTypeFromPath(selectedPath));
  const binaryKind = binaryKindFromPath(selectedPath);
  // Files shown from their bytes cannot be edited as text.
  const isBinary = isImage || binaryKind !== null;
  const [mode, setMode] = useState<"view" | "edit" | "rename">("view");
  const isEditing = mode === "edit";
  const isRenaming = mode === "rename";
  const [draft, setDraft] = useState(displayedContent);
  const [renameError, setRenameError] = useState("");
  const copyMove = useCopyMove();
  const canModifySelectedPath = canModifyPath(includedPaths, selectedPath);
  const foldedOnPhone = useMobileDetailsClass();
  const modifyDisabledTitle = canModifySelectedPath
    ? undefined
    : TOP_LEVEL_SLICE_FOLDER_TITLE;

  useEffect(() => {
    setMode("view");
    setRenameError("");
    setDraft(displayedContent);
  }, [displayedContent, selectedPath]);

  function saveEdit() {
    if (!onStageEdit) {
      return;
    }
    onStageEdit({
      kind: "write",
      path: selectedPath,
      content: draft,
      isNew: false
    });
    setMode("view");
  }

  function saveRename(name: string) {
    if (!onStageEdit) {
      return;
    }
    const validationError = validateEntryName(name);
    if (validationError) {
      setRenameError(validationError);
      return;
    }
    onStageEdit({
      kind: "rename",
      oldPath: selectedPath,
      path: joinRepositoryPath(parentRepositoryPath(selectedPath), name)
    });
    setMode("view");
    setRenameError("");
  }

  // The file's actions. Blame is here, not a button of its own; History and
  // Reader have buttons on a wider screen and items here on a phone, which
  // leaves the path room beside the menu.
  const canBlame = !isBinary && Boolean(sliceRef?.account && sliceRef?.slice && onSelectPath);
  const sliceParams = toSliceRouteParams(sliceRef);
  const readerUrl = sliceParams ? readerHref(sliceParams, selectedPath, at) : "";
  const menuItems: ActionMenuItem[] = [
    ...(canBlame && blame
      ? [
          {
            checked: blame.on,
            label: "Blame",
            onSelect: () => blame.onChange(!blame.on, "")
          }
        ]
      : []),
    ...(readerUrl
      ? [
          {
            label: "Reader",
            onSelect: () => {
              if (onOpenReader) {
                onOpenReader();
              } else if (typeof window !== "undefined") {
                window.location.assign(readerUrl);
              }
            },
            phoneOnly: true
          },
          {
            label: "Copy reader link",
            onSelect: () => {
              const fullUrl =
                typeof window !== "undefined"
                  ? `${window.location.origin}${readerUrl}`
                  : readerUrl;
              void navigator.clipboard?.writeText(fullUrl);
            }
          }
        ]
      : []),
    ...(onOpenPolicy ? [{ label: "Folder policy", onSelect: onOpenPolicy, phoneOnly: true }] : []),
    ...(onOpenHistory ? [{ label: "History", onSelect: onOpenHistory, phoneOnly: true }] : []),
    ...(onStageEdit
      ? [
          ...(isBinary
            ? []
            : [
                {
                  label: "Edit",
                  onSelect: () => {
                    setRenameError("");
                    setDraft(displayedContent);
                    setMode("edit");
                  }
                }
              ]),
          {
            label: "Rename",
            disabled: !canModifySelectedPath,
            onSelect: () => {
              setRenameError("");
              setMode("rename");
            },
            title: modifyDisabledTitle
          },
          ...copyMoveMenuItems(
            copyMove,
            { path: selectedPath, isDirectory: false },
            {
              canModifySource: canModifySelectedPath,
              disabledTitle: TOP_LEVEL_SLICE_FOLDER_TITLE
            }
          ),
          {
            label: "Delete",
            disabled: !canModifySelectedPath,
            onSelect: () => onStageEdit({ kind: "delete", path: selectedPath }),
            title: modifyDisabledTitle,
            tone: "danger" as const
          }
        ]
      : [])
  ];

  return (
    <div className="space-y-3">
      {/* The path, history and file actions fold away on phones until the
          details are opened, unless the file is being edited or renamed. */}
      <SlicePanel className={cn("p-0", !isEditing && !isRenaming && foldedOnPhone)}>
        <div className="border-b border-slate-200 dark:border-zinc-800 px-4 py-4 sm:px-5">
          <div className="flex items-start justify-between gap-3">
            <div className="min-w-0 flex-1">
              <div className="flex items-center gap-2">
                <h1 className="min-w-0 break-all text-base font-semibold text-zinc-950 dark:text-zinc-50">
                  {selectedPath || "Slice root"}
                </h1>
                {selectedPath ? (
                  <CopyButton
                    ariaLabel="Copy file path"
                    className="rounded px-1.5 py-0.5 text-[11px] font-medium text-slate-500 transition hover:bg-slate-100 hover:text-zinc-950 dark:text-zinc-400 dark:hover:bg-zinc-800 dark:hover:text-zinc-50"
                    key={selectedPath}
                    title="Copy file path"
                    value={selectedPath}
                    variant="unstyled"
                  />
                ) : null}
              </div>
              <p className="mt-1 hidden text-xs text-slate-500 dark:text-zinc-400 sm:block">
                Commit{" "}
                <span className="font-mono text-slate-700 dark:text-zinc-300" title={commitId}>
                  {shortHash(commitId)}
                </span>
              </p>
            </div>
            <div className="flex shrink-0 items-center gap-2">
              {readerUrl ? (
                <a
                  className={buttonClassName({
                    className: "py-1.5 font-semibold max-sm:hidden",
                    size: "sm",
                    variant: "secondary"
                  })}
                  href={readerUrl}
                  onClick={(event) => {
                    if (
                      !onOpenReader ||
                      event.defaultPrevented ||
                      event.button !== 0 ||
                      event.metaKey ||
                      event.ctrlKey ||
                      event.shiftKey ||
                      event.altKey
                    ) {
                      return;
                    }
                    event.preventDefault();
                    onOpenReader();
                  }}
                  title="Open distraction-free reader view"
                >
                  Reader
                </a>
              ) : null}
              {onOpenPolicy ? (
                <Button
                  className="py-1.5 font-semibold max-sm:hidden"
                  onClick={onOpenPolicy}
                  size="sm"
                  title="Owners, checks, automations, and secrets for this folder"
                  variant="secondary"
                >
                  Policy
                </Button>
              ) : null}
              {onOpenHistory ? (
                <Button
                  className="py-1.5 font-semibold max-sm:hidden"
                  onClick={onOpenHistory}
                  size="sm"
                  variant="secondary"
                >
                  History
                </Button>
              ) : null}
              {menuItems.length > 0 ? <ActionMenu items={menuItems} label="File actions" /> : null}
            </div>
          </div>
          {isRenaming && canModifySelectedPath ? (
            <div className="mt-3">
              <InlineRenameForm
                directoryPath={parentRepositoryPath(selectedPath)}
                onCancel={() => {
                  setMode("view");
                  setRenameError("");
                }}
                onSave={saveRename}
                originalName={repositoryPathName(selectedPath)}
              />
              {renameError ? (
                <p className="mt-2 text-sm text-rose-700 dark:text-rose-300">{renameError}</p>
              ) : null}
            </div>
          ) : null}
        </div>
        {isEditing ? (
          <div className="p-4 sm:p-5">
            <label className="grid gap-2 text-sm font-medium text-zinc-800 dark:text-zinc-200">
              File content
              <textarea
                className="min-h-80 w-full min-w-0 rounded-md border border-slate-300 dark:border-zinc-700 bg-white dark:bg-zinc-900 px-3 py-2 font-mono text-sm leading-6 text-zinc-950 dark:text-zinc-50 outline-none transition placeholder:text-slate-400 dark:placeholder:text-zinc-500 focus:border-zinc-500 focus:ring-2 focus:ring-zinc-200 dark:focus:ring-zinc-700 sm:min-h-[28rem]"
                onChange={(event) => setDraft(event.target.value)}
                value={draft}
              />
            </label>
            <div className="mt-4 flex flex-wrap gap-2">
              <button
                className="rounded-md bg-zinc-950 dark:bg-zinc-100 px-3 py-2 text-sm font-semibold text-white dark:text-zinc-950 transition hover:bg-zinc-800 dark:hover:bg-white active:scale-[0.98]"
                onClick={saveEdit}
                type="button"
              >
                Save
              </button>
              <button
                className="rounded-md border border-slate-300 dark:border-zinc-700 bg-white dark:bg-zinc-900 px-3 py-2 text-sm font-semibold text-slate-700 dark:text-zinc-300 transition hover:bg-slate-50 dark:hover:bg-zinc-950 active:scale-[0.98]"
                onClick={() => {
                  setDraft(displayedContent);
                  setMode("view");
                }}
                type="button"
              >
                Cancel
              </button>
            </div>
          </div>
        ) : null}
      </SlicePanel>
      {!isEditing ? (
        isImage ? (
          <ImageViewer data={fileData} path={selectedPath} />
        ) : binaryKind ? (
          <BinaryViewer data={fileData} kind={binaryKind} path={selectedPath} />
        ) : (
          <SourceCodeViewer
            blame={blame}
            code={displayedContent}
            fill
            hidePath
            path={selectedPath}
            repo={onSelectPath ? { commitId, includedPaths, onOpenPath: onSelectPath, slice: sliceRef } : undefined}
          />
        )
      ) : null}
    </div>
  );
}
