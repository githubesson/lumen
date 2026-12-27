import assert from "node:assert/strict"
import test from "node:test"
import { anonymousSdk } from "./index.mjs"

test("the pinned Filen SDK exposes the public-link API used by the downloader", () => {
  const cloud = anonymousSdk().cloud()
  assert.equal(typeof cloud.filePublicLinkInfo, "function")
  assert.equal(typeof cloud.directoryPublicLinkInfo, "function")
  assert.equal(typeof cloud.directoryPublicLinkContent, "function")
  assert.equal(typeof cloud.downloadFileToLocal, "function")
})
