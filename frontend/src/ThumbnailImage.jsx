import React, { useEffectEvent, useLayoutEffect, useRef } from "react";
import { getThumbnailUrl } from "../../api/generated/core.js";

// One library per tab. The generated URL includes document ID, file revision,
// source page, width and orientation. Only compressed bytes survive a view.
const cache = new Map();
const pending = new Map();
const budget = 16 * 1024 * 1024;
const capacity = 128;
let bytes = 0;

function discard(url) {
  const item = cache.get(url);
  if (!item) return;
  bytes -= item.blob.size;
  cache.delete(url);
}

export function forgetThumbnails(id, keepRevision) {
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

async function fetchPreview(url, { id, revision, controller }) {
  const { signal } = controller;
  const response = await fetch(url, { signal });
  if (!response.ok) throw new Error("Thumbnail unavailable");
  const blob = await response.blob();
  signal.throwIfAborted();
  if (!blob.size) throw new Error("Empty thumbnail");
  if (blob.size <= budget) {
    cache.set(url, { id, revision, blob });
    bytes += blob.size;
    while (cache.size > capacity || bytes > budget)
      discard(cache.keys().next().value);
  }
  return blob;
}

function acquire(url, id, revision) {
  const hit = cache.get(url);
  if (hit) {
    cache.delete(url);
    cache.set(url, hit);
    return { result: Promise.resolve(hit.blob) };
  }
  let job = pending.get(url);
  if (!job) {
    job = { id, revision, controller: new AbortController(), users: 0 };
    pending.set(url, job);
    job.result = fetchPreview(url, job).finally(() => {
      if (pending.get(url) === job) pending.delete(url);
    });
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
const slots = new WeakMap();
const observer = new IntersectionObserver(
  (entries) => {
    for (const entry of entries) slots.get(entry.target)?.(entry.isIntersecting);
  },
  { rootMargin: "200px", scrollMargin: "200px" }
);

export default function ThumbnailImage({
  id, page, width, revision, original, onError,
}) {
  const ref = useRef(null);
  const url = getThumbnailUrl({ id, page, width, revision, original });
  const fail = useEffectEvent(onError);
  useLayoutEffect(() => {
    if (!revision) return;
    const image = ref.current;
    const slot = image.parentElement;
    let current;
    function leave() {
      current?.release?.();
      current = null;
      if (image.hasAttribute("src")) {
        URL.revokeObjectURL(image.src);
        image.removeAttribute("src");
      }
    }
    slots.set(slot, (visible) => {
      if (!visible) return leave();
      if (current) return;
      const request = acquire(url, id, revision);
      current = request;
      request.result.then(
        (blob) => {
          if (current === request) image.src = URL.createObjectURL(blob);
        },
        (err) => {
          if (current === request && err.name !== "AbortError") fail();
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
