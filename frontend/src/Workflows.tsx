import { useRef, useState, type SubmitEvent } from "react";
import { useQuery } from "@tanstack/react-query";
import { ArrowRight, Pencil, Plus, RefreshCw, Webhook } from "lucide-react";
import { Btn } from "./DocumentDisplay";
import DeletePopup from "./DeletePopup";
import { errorMessage } from "./errors";
import FormDialog from "./FormDialog";
import {
  createWorkflow,
  deleteWorkflow,
  listWorkflows,
  retryWorkflow,
  updateWorkflow,
  type CreateWorkflowParams,
  type UpdateWorkflowParams,
  type Workflow,
} from "../../api/generated/core.ts";
import "./Workflows.css";

type EnabledProps = {
  label: string;
  enabled: boolean;
  disabled: boolean;
  toggle: () => void;
};

function Enabled({ label, enabled, disabled, toggle }: EnabledProps) {
  return (
    <button
      type="button"
      className="workflow-toggle"
      role="switch"
      aria-label={label}
      aria-checked={enabled}
      disabled={disabled}
      onClick={toggle}
    >
      {enabled ? "Enabled" : "Paused"}
    </button>
  );
}

type WorkflowEditorProps = {
  item: Workflow | null;
  busy: boolean;
  error: string;
  save: (params: CreateWorkflowParams | UpdateWorkflowParams) => void;
  remove: (id: number) => Promise<void>;
  close: () => void;
};

function WorkflowEditor({
  item,
  busy,
  error,
  save,
  remove,
  close,
}: WorkflowEditorProps) {
  const [name, setName] = useState(item?.name ?? "");
  const saved = item?.available ? item.webhook : undefined;
  const locked = !!item?.webhook && !item.available;
  const [replacing, setReplacing] = useState(false);
  const [hasURL, setHasURL] = useState(false);
  const [removeSigning, setRemoveSigning] = useState(false);
  const url = useRef<HTMLInputElement>(null);
  const secret = useRef<HTMLInputElement>(null);
  const [enabled, setEnabled] = useState(item?.enabled ?? true);
  const keeping = !!saved && !replacing;
  const signed = keeping && saved.signed;
  const canSave = !busy && !locked && name.trim() && (keeping || hasURL);

  function toggleURL() {
    setReplacing(!replacing);
    setHasURL(false);
    setRemoveSigning(false);
  }

  function submit(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!canSave) return;
    const fields = {
      name: name.trim(),
      trigger: "document.uploaded" as const,
      enabled,
    };
    const signing = removeSigning ? "" : secret.current?.value || undefined;
    if (item && keeping) {
      save({
        ...fields,
        id: item.id,
        action: {
          type: "webhook",
          target: item.action.target,
          secret: signing,
        },
      });
      return;
    }
    const receiver = url.current?.value.trim();
    if (!receiver) return;
    const input: CreateWorkflowParams = {
      ...fields,
      action: { type: "webhook", url: receiver, secret: signing },
    };
    save(item ? { ...input, id: item.id } : input);
  }

  return (
    <FormDialog
      className="workflow-dialog"
      title={item ? "Edit workflow" : "New workflow"}
      {...{ busy, close, submit }}
    >
      <label htmlFor="workflow-name">Name</label>
      <input
        id="workflow-name"
        maxLength={100}
        required
        disabled={busy || locked}
        value={name}
        onChange={(e) => setName(e.target.value)}
      />
      <div className="workflow-trigger">
        Document uploaded <ArrowRight aria-hidden /> Send webhook
      </div>
      {locked ? (
        <div role="status" className="workflow-warning">
          Restore the library’s webhook.key and restart Loom to recover this
          destination.
        </div>
      ) : (
        <>
          <div className="workflow-field">
            {keeping ? (
              <div className="workflow-host">{saved.host}</div>
            ) : (
              <label htmlFor="workflow-url">Webhook URL</label>
            )}
            {saved && (
              <button type="button" disabled={busy} onClick={toggleURL}>
                {replacing ? "Keep saved URL" : "Replace URL"}
              </button>
            )}
          </div>
          {!keeping && (
            <input
              id="workflow-url"
              type="url"
              ref={url}
              required
              disabled={busy}
              placeholder="https://hooks.example.org/loom"
              autoComplete="off"
              autoCapitalize="none"
              spellCheck={false}
              onChange={(e) => setHasURL(!!e.target.value.trim())}
            />
          )}
          <div className="workflow-field">
            {removeSigning ? (
              <span role="status">Signing will be removed.</span>
            ) : (
              <label htmlFor="workflow-secret">Signing secret</label>
            )}
            {signed && (
              <button
                type="button"
                disabled={busy}
                onClick={() => setRemoveSigning(!removeSigning)}
              >
                {removeSigning ? "Undo" : "Remove signing"}
              </button>
            )}
          </div>
          {!removeSigning && (
            <input
              key={String(replacing)}
              id="workflow-secret"
              type="password"
              ref={secret}
              disabled={busy}
              placeholder={
                signed ? "Leave blank to keep the current key" : "Optional"
              }
              autoComplete="new-password"
            />
          )}
        </>
      )}
      {item && !item.webhook ? (
        <div role="status">
          Re-enter the original URL and optional signing secret to reconnect. A
          different URL discards pending and failed deliveries.
        </div>
      ) : replacing ? (
        <div role="status" className="workflow-warning">
          A different URL discards pending and failed deliveries.
          {saved?.signed && " Enter a new secret to keep signing."}
        </div>
      ) : null}
      <Enabled
        label="Enable workflow"
        enabled={enabled}
        disabled={busy || locked}
        toggle={() => setEnabled(!enabled)}
      />
      {!enabled && (
        <div role="status">
          Pausing holds pending deliveries and skips new uploads.
        </div>
      )}
      {error && <div role="alert">{error}</div>}
      <div className="dialog-actions">
        {item && (
          <DeletePopup
            label="Delete workflow"
            note={`Delete “${item.name}” and discard its pending and failed deliveries?`}
            onDelete={() => remove(item.id)}
            disabled={busy}
          />
        )}
        <button type="button" onClick={close} disabled={busy}>
          Cancel
        </button>
        <button className="primary" disabled={!canSave}>
          {item ? "Save" : "Create"}
        </button>
      </div>
    </FormDialog>
  );
}

type DeliveryStatusProps = {
  item: Workflow;
  retry: () => void;
  busy: boolean;
};

function DeliveryStatus({ item, retry, busy }: DeliveryStatusProps) {
  const { available, enabled, pending, failed, last_delivered_at: last } = item;
  return (
    <div className="workflow-status">
      {!available && (
        <span className="workflow-warning">Destination unavailable</span>
      )}
      {pending > 0 && <span>{pending} pending</span>}
      {failed > 0 && <span className="workflow-warning">{failed} failed</span>}
      {failed > 0 && available && enabled && (
        <button
          type="button"
          disabled={busy}
          aria-label={`Retry failed deliveries for ${item.name}`}
          onClick={retry}
        >
          Retry failed
        </button>
      )}
      {last && (
        <time dateTime={last}>
          Last sent{" "}
          {new Date(last).toLocaleString(undefined, {
            dateStyle: "medium",
            timeStyle: "short",
          })}
        </time>
      )}
    </div>
  );
}

type Editor = Workflow | "new" | null;

export default function Workflows({ close }: { close: () => void }) {
  const [editor, edit] = useState<Editor>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const query = useQuery({
    queryKey: ["workflows"],
    queryFn: ({ signal }) => listWorkflows({}, { signal }),
    gcTime: 0,
    refetchOnWindowFocus: !editor,
    refetchInterval: ({ state }) =>
      !editor &&
      state.data?.workflows.some((w) => w.pending && w.available && w.enabled)
        ? 2000
        : false,
  });
  const { workflows = [] } = query.data ?? {};

  // Keep URLs and signing keys out of the mutation cache.
  async function change(request: Promise<Workflow | void>) {
    setBusy(true);
    setError("");
    try {
      await request;
      await query.refetch();
      edit(null);
    } finally {
      setBusy(false);
    }
  }

  function submit(request: Promise<Workflow | void>) {
    change(request).catch((err: unknown) => setError(errorMessage(err)));
  }

  function showEditor(item: Editor) {
    setError("");
    edit(item);
  }

  if (editor) {
    return (
      <WorkflowEditor
        item={editor === "new" ? null : editor}
        busy={busy}
        error={error}
        close={() => showEditor(null)}
        save={(params) =>
          submit(
            "id" in params ? updateWorkflow(params) : createWorkflow(params)
          )
        }
        remove={(id) => change(deleteWorkflow({ id }))}
      />
    );
  }
  return (
    <FormDialog
      className="workflow-dialog"
      title="Workflows"
      close={close}
      busy={busy}
      tools={
        <Btn
          type="button"
          label="Refresh workflows"
          disabled={busy || query.isFetching}
          onClick={() => query.refetch()}
        >
          <RefreshCw className={query.isFetching ? "spin" : ""} />
        </Btn>
      }
    >
      {query.isPending && <div role="status">Loading workflows…</div>}
      {query.error && (
        <div role="alert">Couldn’t load workflows. Try refreshing.</div>
      )}
      {error && <div role="alert">{error}</div>}
      {query.data && !workflows.length && (
        <div className="workflow-empty">
          <Webhook aria-hidden /> Send a webhook when a document is uploaded.
        </div>
      )}
      {workflows.length > 0 && (
        <ul className="workflow-list">
          {workflows.map((item) => (
            <li key={item.id}>
              <div className="workflow-rule">
                <div>
                  <strong>{item.name}</strong>
                  <span>
                    On upload → {item.webhook?.host || "Webhook"}
                    {item.webhook?.signed && " · Signed"}
                  </span>
                </div>
                <Enabled
                  label={`Enable ${item.name}`}
                  enabled={item.enabled}
                  disabled={busy || !item.available}
                  toggle={() =>
                    submit(updateWorkflow({ ...item, enabled: !item.enabled }))
                  }
                />
                <Btn
                  type="button"
                  label={`Edit ${item.name}`}
                  disabled={busy}
                  onClick={() => showEditor(item)}
                >
                  <Pencil />
                </Btn>
              </div>
              <DeliveryStatus
                item={item}
                busy={busy}
                retry={() => submit(retryWorkflow({ id: item.id }))}
              />
            </li>
          ))}
        </ul>
      )}
      {query.data && (
        <button
          className="primary"
          type="button"
          disabled={busy}
          onClick={() => showEditor("new")}
        >
          <Plus /> New workflow
        </button>
      )}
    </FormDialog>
  );
}
