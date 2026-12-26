/**
 * The ETag each cached list was sent with, so the next read of it can ask
 * whether it changed. Kept by the object itself rather than in it or beside
 * it: a local edit makes another object, which has no tag until the server
 * confirms it. A tag on data it wasn't sent with would have the server
 * answer "not modified" for something it never sent.
 */
const tags = new WeakMap<object, string>();

function isObject(data: unknown): data is object {
  return typeof data === "object" && data !== null;
}

export function listTag(data: unknown): string | undefined {
  return isObject(data) ? tags.get(data) : undefined;
}

/** Notes the tag, if there is one, and returns `data`. */
export function tagList<T>(data: T, etag: string | undefined): T {
  if (etag && isObject(data)) tags.set(data, etag);
  return data;
}
