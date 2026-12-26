/**
 * Keep a list's validator (favorites ETag or playlist count marker) by the
 * exact object it describes. A local edit makes another object, which has
 * no tag until the server confirms it.
 */
const tags = new WeakMap<object, string>();

function isObject(data: unknown): data is object {
  return typeof data === "object" && data !== null;
}

export function listTag(data: unknown): string | undefined {
  return isObject(data) ? tags.get(data) : undefined;
}

/** Notes the tag, if there is one, and returns `data`. */
export function tagList<T>(data: T, tag: string | undefined): T {
  if (tag && isObject(data)) tags.set(data, tag);
  return data;
}
