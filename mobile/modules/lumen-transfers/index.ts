import { requireOptionalNativeModule } from "expo-modules-core";

export interface TransferPart {
  disposition: string;
  type?: string;
  uri?: string;
  text?: string;
}
interface TransferResult {
  status: number;
  contentType: string;
  retryAfter?: string;
  text?: string;
  file?: string;
}
interface NativeTransfers {
  send(id: string, url: string, parts: TransferPart[]): Promise<TransferResult>;
  cancel(id: string): Promise<void>;
}

const native = requireOptionalNativeModule<NativeTransfers>("LumenTransfers");
let sequence = 0;

// The module is optional so an OTA update can still run on an older binary.
export const transfer = native && (async (
  url: string,
  parts: TransferPart[],
  signal?: AbortSignal | null,
) => {
  const id = String(++sequence);
  const cancel = () => { void native.cancel(id).catch(() => {}); };
  if (signal?.aborted) throw new Error("Transfer canceled.");
  signal?.addEventListener("abort", cancel, { once: true });
  try {
    return await native.send(id, url, parts);
  } finally {
    signal?.removeEventListener("abort", cancel);
  }
});
