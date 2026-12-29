import { useEffect, useLayoutEffect, useRef, type RefObject } from "react";
import { useQuery } from "@tanstack/react-query";
import { RefreshCw, X } from "lucide-react";
import {
  getMetrics,
  recordSearchLatency,
  type DocumentPage,
  type DocumentSearch,
  type LatencyMetric,
} from "../../api/generated/core.ts";

const operations = {
  ocr: "OCR",
  metadata: "Metadata generation",
  embedding: "Embedding",
  rerank: "Reranking",
  search: "Search",
} satisfies Record<LatencyMetric["name"], string>;
const percentiles = ["p25", "p50", "p75", "p90", "p99"] as const;

function milliseconds(value: number | null) {
  if (value == null) return "—";
  if (value > 0 && value < 0.0001) return "<0.0001";
  return value.toLocaleString("en-US", {
    maximumFractionDigits:
      value < 0.1 ? 4 : value < 100 ? 2 : value < 1000 ? 1 : 0,
  });
}

// One sample per submitted search. Only the elapsed duration leaves this hook.
export function useSearchLatency(
  params: DocumentSearch,
  data: DocumentPage | undefined,
  error: Error | null,
  results: RefObject<HTMLElement | null>
) {
  const pending = useRef<{ term: string; start: number; key?: string } | null>(
    null
  );
  const key = JSON.stringify(params);

  useEffect(() => {
    // A background tab can suspend its animation frames indefinitely.
    const cancel = () => {
      pending.current = null;
    };
    document.addEventListener("visibilitychange", cancel);
    return () => document.removeEventListener("visibilitychange", cancel);
  }, []);

  useLayoutEffect(() => {
    const request = pending.current;
    if (!request || request.term !== params.q) return;
    request.key ??= key;
    if (request.key !== key || error) {
      pending.current = null;
      return;
    }
    if (!data) return;

    // Wait for the virtual rows (or the empty state) and a paint opportunity.
    // An intervening edit supersedes this sample even during the debounce.
    let frame = requestAnimationFrame(() => {
      if (pending.current !== request) return;
      if (
        !results.current?.querySelector(data.total ? ".document" : ".empty")
      ) {
        pending.current = null;
        return;
      }
      frame = requestAnimationFrame(() => {
        if (pending.current !== request) return;
        pending.current = null;
        const elapsed = performance.now() - request.start;
        if (document.visibilityState === "visible" && elapsed <= 1_800_000) {
          recordSearchLatency({ duration_ms: elapsed }).catch(() => {});
        }
      });
    });
    return () => cancelAnimationFrame(frame);
  }, [params.q, key, data, error, results]);

  return (term: string) => {
    pending.current =
      term && term !== params.q ? { term, start: performance.now() } : null;
  };
}

export default function Metrics({ close }: { close: () => void }) {
  const dialog = useRef<HTMLDialogElement>(null);
  const { data, error, refetch, isFetching } = useQuery({
    queryKey: ["metrics"],
    queryFn: ({ signal }) => getMetrics({}, { signal }),
    gcTime: 0,
    refetchInterval: 10_000,
  });
  useEffect(() => {
    dialog.current?.showModal();
    const previous = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      document.body.style.overflow = previous;
    };
  }, []);

  return (
    <dialog
      ref={dialog}
      aria-labelledby="metrics-title"
      className="metrics-dialog"
      onClose={close}
      onClick={(e) => {
        if (e.target === e.currentTarget) e.currentTarget.close();
      }}
    >
      <div className="metrics-content">
        <header>
          <h2 id="metrics-title">Development metrics</h2>
          <button
            aria-label="Refresh metrics"
            title="Refresh"
            disabled={isFetching}
            onClick={() => refetch()}
          >
            <RefreshCw className={isFetching ? "spin" : ""} />
          </button>
          <button
            aria-label="Close metrics"
            title="Close"
            onClick={() => dialog.current?.close()}
          >
            <X />
          </button>
        </header>
        {data?.refresh && data.refresh.total > 0 && (
          <div className="refresh-progress">
            <div>
              <span>OCR refresh</span>
              <span>
                {data.refresh.applied + data.refresh.staged} /{" "}
                {data.refresh.total} processed
                {data.refresh.failed > 0 && ` · ${data.refresh.failed} failed`}
              </span>
            </div>
            <progress
              aria-label="OCR refresh"
              max={data.refresh.total}
              value={data.refresh.applied + data.refresh.staged}
            />
            {(data.refresh.staged > 0 || data.pending_chunks > 0) && (
              <div>
                <span>
                  {data.refresh.staged > 0 &&
                    `${data.refresh.staged} awaiting import`}
                </span>
                <span>
                  {data.pending_chunks > 0 &&
                    `${data.pending_chunks.toLocaleString()} passages awaiting embeddings`}
                </span>
              </div>
            )}
          </div>
        )}
        {error && (
          <div role="alert">Couldn’t load metrics. Try refreshing.</div>
        )}
        {!data && !error && <div role="status">Loading metrics…</div>}
        {data && (
          <table aria-label="Latency in milliseconds" aria-busy={isFetching}>
            <caption>
              Latency in milliseconds · Latest 10,000 samples per operation
            </caption>
            <thead>
              <tr>
                <th scope="col">Operation</th>
                <th scope="col">Samples</th>
                {percentiles.map((p) => (
                  <th key={p} scope="col">
                    {p.toUpperCase()}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody>
              {data.metrics.map((metric) => (
                <tr key={metric.name}>
                  <th scope="row">{operations[metric.name] || metric.name}</th>
                  <td
                    className="sample-count"
                    data-unit={metric.count === 1 ? " sample" : " samples"}
                  >
                    {metric.count.toLocaleString("en-US")}
                  </td>
                  {percentiles.map((p) => (
                    <td key={p} data-percentile={p.toUpperCase()}>
                      {milliseconds(metric[p])}
                    </td>
                  ))}
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
    </dialog>
  );
}
