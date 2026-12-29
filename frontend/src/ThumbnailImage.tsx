import { useEffectEvent, useLayoutEffect, useRef } from "react";
import {
  getThumbnailUrl,
  type GetThumbnailParams,
} from "../../api/generated/core.ts";

type Thumbnail = { id: number; revision: string };
type FetchJob = Thumbnail & {
  controller: AbortController;
  users: number;
  result: Promise<Blob>;
};
type Preview = { result: Promise<Blob>; release?: () => void };

// One library per tab. The generated URL includes document ID, file revision,
// source page, width and orientation. Only compressed bytes survive a view.
const cache = new Map<string, Thumbnail & { blob: Blob }>();
const pending = new Map<string, FetchJob>();
const budget = 16 * 1024 * 1024;
const capacity = 128;
let bytes = 0;

function discard(url: string) {
  const item = cache.get(url);
  if (!item) return;
  bytes -= item.blob.size;
  cache.delete(url);
}

export function forgetThumbnails(id: number, keepRevision?: string) {
  for (const [url, item] of cache) {
    if (item.id === id && item.revision !== keepRevision) discard(url);
  }
  for (const [url, job] of pending) {
    if (job.id === id && job.revision !== keepRevision) {
      pending.delete(url);
      job.controller.abort();
    }
  }
}

async function fetchPreview(
  url: string,
  thumbnail: Thumbnail,
  signal: AbortSignal
) {
  const response = await fetch(url, { signal });
  if (!response.ok) throw new Error("Thumbnail unavailable");
  const blob = await response.blob();
  signal.throwIfAborted();
  if (!blob.size) throw new Error("Empty thumbnail");
  if (blob.size <= budget) {
    cache.set(url, { ...thumbnail, blob });
    bytes += blob.size;
    for (const oldest of cache.keys()) {
      if (cache.size <= capacity && bytes <= budget) break;
      discard(oldest);
    }
  }
  return blob;
}

function acquire(url: string, id: number, revision: string): Preview {
  const hit = cache.get(url);
  if (hit) {
    cache.delete(url);
    cache.set(url, hit);
    return { result: Promise.resolve(hit.blob) };
  }
  let job = pending.get(url);
  if (!job) {
    const controller = new AbortController();
    const result = fetchPreview(
      url,
      { id, revision },
      controller.signal
    ).finally(() => {
      if (pending.get(url)?.controller === controller) pending.delete(url);
    });
    job = { id, revision, controller, result, users: 0 };
    pending.set(url, job);
  }
  job.users++;
  return {
    result: job.result,
    release() {
      if (--job.users === 0 && pending.get(url) === job) {
        pending.delete(url);
        job.controller.abort();
      }
    },
  };
}

// A PDF can have hundreds of thumbnail slots. Observe the fixed-size slot
// rather than a not-yet-loaded image, and release decoded images on scroll.
const slots = new WeakMap<Element, (visible: boolean) => void>();
const observer = new IntersectionObserver(
  (entries) => {
    for (const entry of entries)
      slots.get(entry.target)?.(entry.isIntersecting);
  },
  { rootMargin: "200px", scrollMargin: "200px" }
);

export default function ThumbnailImage({
  onError,
  ...params
}: GetThumbnailParams & { page: number; width: number; onError: () => void }) {
  const ref = useRef<HTMLImageElement>(null);
  const { id, revision } = params;
  const url = getThumbnailUrl(params);
  const fail = useEffectEvent(onError);
  useLayoutEffect(() => {
    const image = ref.current;
    if (!revision || !image?.parentElement) return;
    const slot = image.parentElement;
    let current: Preview | null = null;
    const leave = () => {
      current?.release?.();
      current = null;
      if (image.hasAttribute("src")) {
        URL.revokeObjectURL(image.src);
        image.removeAttribute("src");
      }
    };
    slots.set(slot, (visible) => {
      if (!visible) return leave();
      if (current) return;
      const request = acquire(url, id, revision);
      current = request;
      request.result.then(
        (blob) => {
          if (current === request) image.src = URL.createObjectURL(blob);
        },
        (err: unknown) => {
          if (
            current !== request ||
            (err instanceof Error && err.name === "AbortError")
          )
            return;
          fail();
        }
      );
    });
    observer.observe(slot);
    return () => {
      observer.unobserve(slot);
      slots.delete(slot);
      leave();
    };
  }, [id, revision, url]);

  return (
    <img
      alt=""
      draggable={false}
      decoding="async"
      ref={ref}
      loading="lazy"
      src={revision ? undefined : url}
      onError={() => {
        discard(url);
        onError();
      }}
    />
  );
}
