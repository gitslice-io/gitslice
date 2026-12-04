import type { ReactNode } from "react";

import { configExamples } from "./configExamples";
import {
  generatedConfigFiles,
  type GeneratedConfigField,
  type GeneratedConfigFile,
  type GeneratedConfigObject
} from "./configReferenceData.generated";
import {
  BulletPoint,
  CommandBlock,
  DocLink,
  DocSectionCard,
  DocTable,
  InlineCode,
  PageHeader,
  docTextLinkClass
} from "./DocParts";
import type { DocSection } from "./docData";

function renderTypeCell(field: GeneratedConfigField): ReactNode {
  const typeEl = (
    <code className="font-mono text-[0.8125rem] text-slate-700 [overflow-wrap:anywhere] dark:text-zinc-300">
      {field.type}
    </code>
  );
  if (field.refObjectId) {
    return (
      <a className={docTextLinkClass} href={`#${field.refObjectId}`}>
        {typeEl}
      </a>
    );
  }
  return typeEl;
}

function renderKeyCell(field: GeneratedConfigField): ReactNode {
  return (
    <div className="flex flex-wrap items-center gap-1.5">
      <span>{field.key}</span>
      {field.required ? (
        <span className="rounded bg-amber-100 px-1.5 py-0.5 font-sans text-[0.6875rem] font-semibold uppercase tracking-wide text-amber-900 dark:bg-amber-950/80 dark:text-amber-200">
          required
        </span>
      ) : null}
    </div>
  );
}

function renderDetailsCell(field: GeneratedConfigField): ReactNode {
  return (
    <div className="space-y-1.5">
      <p>{field.description}</p>
      {field.defaultValue || (field.allowedValues && field.allowedValues.length > 0) ? (
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-slate-500 dark:text-zinc-400">
          {field.defaultValue ? (
            <span>
              Default: <InlineCode>{field.defaultValue}</InlineCode>
            </span>
          ) : null}
          {field.allowedValues && field.allowedValues.length > 0 ? (
            <span className="flex flex-wrap items-center gap-1">
              <span>Allowed:</span>
              {field.allowedValues.map((val) => (
                <InlineCode key={val}>{val}</InlineCode>
              ))}
            </span>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}

function ConfigObjectBlock({
  isRoot,
  obj
}: {
  isRoot: boolean;
  obj: GeneratedConfigObject;
}) {
  return (
    <div className="scroll-mt-20 pt-4 first:pt-2" id={obj.id}>
      <div className="flex flex-wrap items-baseline gap-2">
        <h3 className="font-mono text-[0.9375rem] font-semibold text-zinc-950 dark:text-zinc-50">
          {isRoot ? "Top-level keys" : obj.path}
        </h3>
        <span className="rounded bg-slate-100 px-1.5 py-0.5 font-mono text-[0.75rem] text-slate-600 dark:bg-zinc-800 dark:text-zinc-400">
          {obj.messageName}
        </span>
      </div>
      {!isRoot ? (
        <p className="mt-1 text-sm text-slate-600 dark:text-zinc-400">{obj.description}</p>
      ) : null}
      <DocTable
        ariaLabel={`${obj.messageName} YAML fields`}
        firstColMono
        head={["Key", "Type", "Details"]}
        rows={obj.fields.map((field) => [
          renderKeyCell(field),
          renderTypeCell(field),
          renderDetailsCell(field)
        ])}
      />
    </div>
  );
}

function ConfigFileSection({ file }: { file: GeneratedConfigFile }) {
  const example = configExamples[file.slug];

  return (
    <DocSectionCard id={file.slug} title={file.title}>
      <p>{file.summary}</p>
      <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-sm text-slate-600 dark:text-zinc-400">
        <span>
          Schema source: <InlineCode>{file.protoFile}</InlineCode>
        </span>
        {file.guideSection && file.guideLabel ? (
          <span>
            Walkthrough:{" "}
            <DocLink section={file.guideSection as DocSection}>{file.guideLabel}</DocLink>
          </span>
        ) : null}
      </div>
      <p className="rounded-lg border border-slate-200/90 bg-slate-50/80 px-3.5 py-2.5 text-sm leading-6 text-slate-700 dark:border-zinc-800 dark:bg-zinc-900/60 dark:text-zinc-300">
        <span className="font-semibold text-zinc-950 dark:text-zinc-50">Loading &amp; scope: </span>
        {file.resolution}
      </p>

      {example ? (
        <CommandBlock label={`${file.filename} example`} lang="yaml" title={file.title}>
          {example}
        </CommandBlock>
      ) : null}

      <div className="space-y-4">
        {file.objects.map((obj, index) => (
          <ConfigObjectBlock isRoot={index === 0} key={obj.id} obj={obj} />
        ))}
      </div>
    </DocSectionCard>
  );
}

export function ConfigReferenceDoc() {
  return (
    <div>
      <PageHeader
        description="Complete YAML syntax reference for every repository configuration file under .gitslice/, generated directly from proto/config/v1/*.proto."
        section="config"
        title="Config Reference"
      />

      <DocSectionCard id="overview" title="Overview & shared rules">
        <p>
          Repository policies, CI checks, automations, local hooks, merge rules, and agent harness
          settings live in versioned YAML files inside a folder&apos;s{" "}
          <InlineCode>.gitslice/</InlineCode> directory. All schemas below are generated from the
          canonical protobuf definitions in <InlineCode>proto/config/v1/*.proto</InlineCode>.
        </p>

        <DocTable
          ariaLabel="Supported .gitslice configuration files"
          firstColMono
          head={["File", "Purpose"]}
          rows={generatedConfigFiles.map((file) => [
            <a className={docTextLinkClass} href={`#${file.slug}`} key={file.slug}>
              {file.title}
            </a>,
            file.summary
          ])}
        />

        <ul className="list-disc space-y-2 pl-5">
          <BulletPoint label="Folder-scoped spine resolution:">
            Config files may live in any folder. Policy lookups walk upward nearest-first and stop
            at <InlineCode>/&lt;account&gt;/.gitslice/</InlineCode> — rules never cross account
            boundaries.
          </BulletPoint>
          <BulletPoint label="Landed-base trust model:">
            Server-enforced policies (<InlineCode>automations.yaml</InlineCode>,{" "}
            <InlineCode>checks.yaml</InlineCode>, <InlineCode>merge.yaml</InlineCode>,{" "}
            <InlineCode>owners.yaml</InlineCode>) and local <InlineCode>hooks.yaml</InlineCode>{" "}
            are read from landed <InlineCode>main</InlineCode>, never from an unsubmitted
            changeset.
          </BulletPoint>
          <BulletPoint label="Strict schema validation:">
            Every file requires <InlineCode>version: 1</InlineCode>, rejects unknown YAML keys, and
            uses relative doublestar globs (<InlineCode>**/*.go</InlineCode>) scoped to the
            enclosing folder.
          </BulletPoint>
          <BulletPoint label="Duration syntax:">
            Fields typed <InlineCode>duration</InlineCode> accept Go duration strings such as{" "}
            <InlineCode>30s</InlineCode>, <InlineCode>15m</InlineCode>, or{" "}
            <InlineCode>1h30m</InlineCode>.
          </BulletPoint>
        </ul>
      </DocSectionCard>

      <DocSectionCard id="validate" title="Validate locally & in CI">
        <p>
          Validate every <InlineCode>.gitslice/*.yaml</InlineCode> file (including cross-file{" "}
          <InlineCode>checks.yaml</InlineCode> references from{" "}
          <InlineCode>automations.yaml</InlineCode>) before creating or submitting a changeset:
        </p>
        <CommandBlock label="validate config commands" lang="bash">{`# Validate all .gitslice/*.yaml files in the workspace (alias: gs lint)
gs validate

# Run strictly offline without contacting the server
gs validate --local

# Validate a specific config file
gs validate .gitslice/checks.yaml`}</CommandBlock>
        <p>
          When updating any schema in <InlineCode>proto/config/v1/*.proto</InlineCode>, regenerate
          Go stubs and this reference page together with <InlineCode>make proto</InlineCode> (or{" "}
          <InlineCode>go generate ./internal/configvalidate</InlineCode>).
        </p>
      </DocSectionCard>

      {generatedConfigFiles.map((file) => (
        <ConfigFileSection file={file} key={file.slug} />
      ))}
    </div>
  );
}
