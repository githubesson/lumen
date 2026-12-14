import { ApiError } from "@music-library/core";
import { File } from "expo-file-system";
import { fetch as reactNativeFetch } from "whatwg-fetch";

type NativePart = (
  | { uri: string; name?: string; type?: string }
  | { string: string }
) & { headers?: Record<string, string> };
type NativeFormData = FormData & { getParts(): NativePart[] };

// Custom video responses stay on disk. A WeakMap attaches the file only to
// this exact response, never to a URL or a server-controlled header.
const responseFiles = new WeakMap<Response, string>();
export function takeResponseFile(response: Response) {
  const uri = responseFiles.get(response);
  responseFiles.delete(response);
  return uri;
}

/**
 * Route large iOS uploads to the file-backed transport. Older binaries and
 * other forms still use React Native XHR for URI parts, which Expo fetch
 * cannot encode. Refuse missing files up front since iOS XHR can hang when
 * one of its native file reads fails.
 */
export async function formFetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  const body = init?.body;
  if (body instanceof FormData) {
    const parts = (body as NativeFormData).getParts();
    for (const part of parts) {
      if ("uri" in part && isMissingFile(part.uri)) {
        throw new ApiError(0, `${part.name ?? "A file"} is no longer on this device. Choose it again.`);
      }
    }
    if (
      process.env.EXPO_OS === "ios" && typeof input === "string" &&
      init?.method === "POST" && /\/(?:library\/upload|story-background)$/.test(input) &&
      parts.length && parts.every((p) => p.headers?.["content-disposition"] &&
        ("string" in p || p.uri?.startsWith("file://")))
    ) {
      const { transfer } = await import("../modules/lumen-transfers");
      if (transfer) {
        const result = await transfer(input, parts.map((part) => ({
          disposition: part.headers!["content-disposition"],
          ...("uri" in part ? { uri: part.uri, type: part.type } : { text: part.string }),
        })), init.signal);
        const response = new Response(result.file || result.status === 204 ? null : result.text, {
          status: result.status,
          headers: {
            "content-type": result.contentType,
            ...(result.retryAfter ? { "retry-after": result.retryAfter } : {}),
          },
        });
        if (result.file) responseFiles.set(response, result.file);
        return response;
      }
    }
  }
  return reactNativeFetch(input, init);
}

function isMissingFile(uri: string): boolean {
  if (!uri.startsWith("file:")) return false;
  try {
    return !new File(uri).exists;
  } catch {
    // A URI expo-file-system can't parse: let React Native try it.
    return false;
  }
}
