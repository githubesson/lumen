import assert from "node:assert/strict"
import { spawn } from "node:child_process"
import { once } from "node:events"
import { writeFileSync } from "node:fs"
import fs, { mkdtemp, readFile, readdir, rm, utimes, writeFile } from "node:fs/promises"
import os from "node:os"
import path from "node:path"
import { createInterface } from "node:readline"
import test from "node:test"
import { fileURLToPath, pathToFileURL } from "node:url"

import {
  downloadFolderLink,
  downloadSingleFile,
  exceedsSizeLimit,
  parseShareUrl,
  removeStaleParts
} from "./index.mjs"

async function temporaryDirectory(t) {
  const directory = await mkdtemp(path.join(os.tmpdir(), "lumen-filen-test-"))
  t.after(() => rm(directory, { recursive: true, force: true }))
  return directory
}

test("parses the public-link id and fragment key", () => {
  assert.deepEqual(
    parseShareUrl("https://drive.filen.io/d/folder-id%23secret-key"),
    { uuid: "folder-id", key: "secret-key", typeHint: "d" }
  )
})

test("authenticates a file link and reuses a retained download", async t => {
  const outDir = await temporaryDirectory(t)
  let downloads = 0
  const cloud = {
    async filePublicLinkInfo(input) {
      assert.equal(input.password, "link-password")
      return {
        name: "song.mp3",
        size: 5,
        uuid: "file-id",
        bucket: "bucket",
        region: "region",
        chunks: 1,
        version: 2
      }
    },
    async downloadFileToLocal({ to }) {
      downloads += 1
      await writeFile(to, "audio")
    }
  }

  await downloadSingleFile(cloud, "link-id", "link-key", "link-password", outDir)
  await downloadSingleFile(cloud, "link-id", "link-key", "link-password", outDir, {
    "song.mp3": { path: path.join(outDir, "song.mp3"), size: 5, fileSize: 5 }
  })

  assert.equal(downloads, 1)
  assert.equal(await readFile(path.join(outDir, "song.mp3"), "utf8"), "audio")
})

test("the exclusive copy fallback preserves a file arriving mid-download", async t => {
  const outDir = await temporaryDirectory(t)
  t.mock.method(fs, "link", async () => { throw Object.assign(new Error("unsupported"), { code: "ENOTSUP" }) })
  const cloud = {
    async filePublicLinkInfo() {
      return { name: "song.mp3", size: 5, uuid: "file-id" }
    },
    async downloadFileToLocal({ to }) {
      await writeFile(path.join(outDir, "song.mp3"), "other")
      await writeFile(to, "audio")
    }
  }
  for (let i = 0; i < 2; i++) await downloadSingleFile(cloud, "link", "key", "", outDir)
  assert.deepEqual((await readdir(outDir)).sort(), ["song-1.mp3", "song.mp3"])
  assert.equal(await readFile(path.join(outDir, "song.mp3"), "utf8"), "other")
  assert.equal(await readFile(path.join(outDir, "song-1.mp3"), "utf8"), "audio")
})

test("a temporary file cleanup failure cannot republish a completed track", async t => {
  const outDir = await temporaryDirectory(t)
  const cloud = {
    async filePublicLinkInfo() {
      return { name: "song.mp3", size: 5, uuid: "file-id" }
    },
    async downloadFileToLocal({ to }) {
      await writeFile(to, "audio")
    }
  }
  t.mock.method(fs, "rm", async () => { throw new Error("busy") }, { times: 1 })
  await downloadSingleFile(cloud, "link", "key", "", outDir)
  const installed = (await readdir(outDir)).filter(name => !name.endsWith(".part"))
  assert.deepEqual(installed, ["song.mp3"])
  assert.equal(await readFile(path.join(outDir, "song.mp3"), "utf8"), "audio")
})

test("equal-size folder entries with the same sanitized name survive a rescan", async t => {
  const outDir = await temporaryDirectory(t)
  const album = path.join(outDir, "Album")
  const prefix = "x".repeat(128 * 1024)
  const cloud = {
    async directoryPublicLinkInfo() {
      return { metadata: { name: "Album" }, parent: "root" }
    },
    async directoryPublicLinkContent() {
      return {
        files: ["A:B.mp3", "A?B.mp3"].map((name, i) => ({
          uuid: String(i), size: prefix.length + 1, metadata: { name, key: "key" }
        })),
        folders: []
      }
    },
    async downloadFileToLocal({ to, uuid }) {
      await writeFile(to, prefix + uuid)
    }
  }
  for (let i = 0; i < 2; i++) await downloadFolderLink(cloud, "link", "key", "", outDir)
  assert.deepEqual((await readdir(album)).sort(), ["A_B-1.mp3", "A_B.mp3"])
  assert.equal(await readFile(path.join(album, "A_B.mp3"), "utf8"), prefix + "0")
  assert.equal(await readFile(path.join(album, "A_B-1.mp3"), "utf8"), prefix + "1")
})

test("lists an authenticated folder and downloads its supported files", async t => {
  const outDir = await temporaryDirectory(t)
  const cloud = {
    async directoryPublicLinkInfo() {
      return {
        hasPassword: true,
        metadata: { name: "Album" },
        salt: "salt",
        parent: "root"
      }
    },
    async directoryPublicLinkContent(input) {
      assert.equal(input.password, "link-password")
      assert.equal(input.salt, "salt")
      return {
        files: [{
          uuid: "track-id",
          bucket: "bucket",
          region: "region",
          chunks: 1,
          version: 2,
          size: 5,
          metadata: { name: "track.flac", key: "file-key" }
        }],
        folders: []
      }
    },
    async downloadFileToLocal({ to }) {
      await writeFile(to, "audio")
    }
  }

  await downloadFolderLink(cloud, "link-id", "link-key", "link-password", outDir)

  assert.equal(
    await readFile(path.join(outDir, "Album", "track.flac"), "utf8"),
    "audio"
  )
})

test("rejects truncated downloads and removes partial files", async t => {
  const outDir = await temporaryDirectory(t)
  const cloud = {
    async filePublicLinkInfo() {
      return {
        name: "broken.mp3",
        size: 10,
        uuid: "file-id",
        bucket: "bucket",
        region: "region",
        chunks: 1,
        version: 2
      }
    },
    async downloadFileToLocal({ to }) {
      await writeFile(to, "short")
    }
  }

  await assert.rejects(
    downloadSingleFile(cloud, "link-id", "link-key", "", outDir),
    /download size mismatch/
  )
  assert.deepEqual(await readdir(outDir), [])
})

test("folder scans report each outcome and continue after a failed transfer", async t => {
  const outDir = await temporaryDirectory(t)
  const events = []
  t.mock.method(console, "log", line => events.push(JSON.parse(line)))
  const cloud = {
    async directoryPublicLinkInfo() {
      return { metadata: { name: "Album" }, parent: "root" }
    },
    async directoryPublicLinkContent() {
      return {
        files: ["broken.mp3", "notes.txt", "locked.mp3", "song.mp3"].map(name => ({
          uuid: name, metadata: { name, key: "track-key" }, size: 5
        })),
        folders: []
      }
    },
    async downloadFileToLocal({ uuid, to, key }) {
      assert.equal(key, "track-key")
      if (uuid === "locked.mp3") throw Object.assign(new Error("locked"), { code: "EROFS" })
      await writeFile(to, uuid === "broken.mp3" ? "bad" : "audio")
    }
  }
  await assert.rejects(downloadFolderLink(cloud, "link", "key", "", outDir), /1 file\(s\) failed/)
  assert.deepEqual(events.map(e => [e.relPath, e.status]), [
    ["broken.mp3", "failed"], ["notes.txt", "skipped"],
    ["locked.mp3", "skipped"], ["song.mp3", "downloaded"]
  ])
  assert.deepEqual(await readdir(path.join(outDir, "Album")), ["song.mp3"])
})

test("long Unicode filenames leave room for the extension and the temporary suffix", async t => {
  const outDir = await temporaryDirectory(t)
  const cloud = {
    async filePublicLinkInfo() {
      return { name: "🎵".repeat(150) + ".flac", size: 5, uuid: "file-id" }
    },
    async downloadFileToLocal({ to }) {
      await writeFile(to, "audio")
    }
  }
  await downloadSingleFile(cloud, "link", "key", "", outDir)
  const [name] = await readdir(outDir)
  assert.match(name, /^🎵+\.flac$/u)
  assert.equal(await readFile(path.join(outDir, name), "utf8"), "audio")
})

for (const kind of ["file", "folder"]) {
  test(`${kind} links retry ingest of only the recorded source and size`, async t => {
    const outDir = await temporaryDirectory(t)
    const events = []
    t.mock.method(console, "log", line => events.push(JSON.parse(line)))
    let downloads = 0
    const file = { name: "a:b.flac", uuid: "id", size: 4 }
    const cloud = {
      async filePublicLinkInfo() { return file },
      async directoryPublicLinkInfo() { return { metadata: { name: "Album" }, parent: "root" } },
      async directoryPublicLinkContent() {
        return { files: [{ ...file, metadata: { name: file.name, key: "key" } }], folders: [] }
      },
      async downloadFileToLocal({ to, size }) {
        downloads++
        await writeFile(to, Buffer.alloc(size, downloads))
      }
    }
    const download = kind === "file" ? downloadSingleFile : downloadFolderLink
    const retained = {}
    const scan = () => download(cloud, "link", "key", "", outDir, retained)
    await scan()
    const original = events[0].path
    retained[file.name] = { path: original, size: 4, fileSize: 4, retryIngest: true }
    await scan()
    assert.equal(downloads, 1)
    assert.deepEqual(events[1], { event: "file", status: "existing", path: original, relPath: file.name, size: 4 })
    file.name = "a?b.flac" // same sanitized name
    await scan()
    file.name = "a:b.flac"
    file.size = 5
    await scan()
    assert.equal(downloads, 3)
    assert.deepEqual(await readFile(original), Buffer.alloc(4, 1))
  })

  test(`${kind} links reuse deduplicated audio and recover when it goes missing`, async t => {
    const outDir = await temporaryDirectory(t)
    const canonicalDir = await temporaryDirectory(t)
    const canonical = path.join(canonicalDir, "canonical.mp3")
    // Same audio can have a different total size because of tags.
    await writeFile(canonical, "audio with different tags")
    const retained = {
      "song.mp3": { path: canonical, size: 5, fileSize: 25 }
    }
    let downloads = 0
    const cloud = {
      async filePublicLinkInfo() {
        return { name: "song.mp3", size: 5, uuid: "file-id" }
      },
      async directoryPublicLinkInfo() {
        return { metadata: { name: "Album" }, parent: "root" }
      },
      async directoryPublicLinkContent() {
        return {
          files: [{ uuid: "file-id", size: 5, metadata: { name: "song.mp3", key: "key" } }],
          folders: []
        }
      },
      async downloadFileToLocal({ to }) {
        downloads++
        await writeFile(to, "audio")
      }
    }
    const download = kind === "file" ? downloadSingleFile : downloadFolderLink
    for (let i = 0; i < 2; i++) {
      await download(cloud, "link", "key", "", outDir, retained)
    }
    assert.equal(downloads, 0)
    assert.deepEqual(await readdir(outDir), [])
    await rm(canonical)
    await download(cloud, "link", "key", "", outDir, retained)
    assert.equal(downloads, 1)
  })
}

for (const scenario of ["changed source size", "empty canonical", "truncated canonical", "directory canonical"]) {
  test(`does not reuse a retained file with ${scenario}`, async t => {
    const outDir = await temporaryDirectory(t)
    const canonicalDir = await temporaryDirectory(t)
    let canonical = path.join(canonicalDir, "canonical.mp3")
    await writeFile(canonical, scenario === "empty canonical" ? "" : "audio")
    if (scenario === "directory canonical") canonical = canonicalDir
    const retained = {
      "song.mp3": {
        path: canonical,
        size: scenario === "changed source size" ? 10 : 5,
        fileSize: scenario === "truncated canonical" ? 10 : 5
      }
    }
    let downloads = 0
    const cloud = {
      async filePublicLinkInfo() { return { name: "song.mp3", size: 5, uuid: "file-id" } },
      async downloadFileToLocal({ to }) { downloads++; await writeFile(to, "audio") }
    }
    await downloadSingleFile(cloud, "link", "key", "", outDir, retained)
    assert.equal(downloads, 1)
  })
}

test("exceedsSizeLimit rejects oversized declared sizes and chunk counts", () => {
  const MiB = 1024 * 1024
  assert.equal(exceedsSizeLimit(10 * MiB, 10, 100 * MiB), false)
  assert.equal(exceedsSizeLimit(101 * MiB, 101, 100 * MiB), true)
  // A small declared size cannot hide a huge chunk count.
  assert.equal(exceedsSizeLimit(1 * MiB, 5000, 100 * MiB), true)
  assert.equal(exceedsSizeLimit("not a number", 1, 100 * MiB), true)
})

test("a download past the per-file timeout is aborted and its temp file removed", { timeout: 5000 }, async t => {
  const outDir = await temporaryDirectory(t)
  let aborted = false
  const cloud = {
    async filePublicLinkInfo() {
      return { name: "slow.mp3", size: 5, uuid: "file-id", chunks: 1 }
    },
    async downloadFileToLocal({ to, abortSignal }) {
      writeFileSync(to, "par")
      await new Promise((_, reject) => abortSignal.addEventListener("abort", () => {
        aborted = true
        reject(new Error("Aborted"))
      }))
    }
  }
  const previous = process.env.FILEN_FILE_TIMEOUT_MS
  t.after(() => {
    if (previous === undefined) delete process.env.FILEN_FILE_TIMEOUT_MS
    else process.env.FILEN_FILE_TIMEOUT_MS = previous
  })
  process.env.FILEN_FILE_TIMEOUT_MS = "100"
  await assert.rejects(downloadSingleFile(cloud, "link", "key", "", outDir), /timed out/)
  assert.equal(aborted, true)
  assert.deepEqual(await readdir(outDir), [])
})

test("removeStaleParts deletes only old temp files of that target", async t => {
  const dir = await temporaryDirectory(t)
  const target = path.join(dir, "song.mp3")
  const old = path.join(dir, ".song.mp3.0b6e7c9a-3a63-4f1e-9a52-0d2f1d3b8c11.part")
  // Downloaded as song-2.mp3 because song.mp3 was taken then.
  const renamed = path.join(dir, ".song-2.mp3.3b6e7c9a-3a63-4f1e-9a52-0d2f1d3b8c11.part")
  const fresh = path.join(dir, ".song.mp3.1b6e7c9a-3a63-4f1e-9a52-0d2f1d3b8c11.part")
  const other = path.join(dir, ".other.mp3.2b6e7c9a-3a63-4f1e-9a52-0d2f1d3b8c11.part")
  const similar = path.join(dir, ".song-live.mp3.4b6e7c9a-3a63-4f1e-9a52-0d2f1d3b8c11.part")
  const tracker = path.join(dir, ".song.mp3.123456789.part")
  for (const p of [old, renamed, fresh, other, similar, tracker]) await writeFile(p, "x")
  const hourAgo = new Date(Date.now() - 60 * 60 * 1000)
  for (const p of [old, renamed, other, similar, tracker]) await utimes(p, hourAgo, hourAgo)
  await removeStaleParts(target, 60 * 1000)
  assert.deepEqual(
    (await readdir(dir)).sort(),
    [tracker, other, similar, fresh].map(p => path.basename(p)).sort()
  )
})

test("a download moved to a free name still clears temp files left under the name it was for", async t => {
  const outDir = await temporaryDirectory(t)
  // A run killed mid-download left this; another file took song.mp3 since.
  const stale = path.join(outDir, ".song.mp3.0b6e7c9a-3a63-4f1e-9a52-0d2f1d3b8c11.part")
  await writeFile(stale, "par")
  const longAgo = new Date(Date.now() - 24 * 60 * 60 * 1000)
  await utimes(stale, longAgo, longAgo)
  await writeFile(path.join(outDir, "song.mp3"), "other release")
  const cloud = {
    async filePublicLinkInfo() {
      return { name: "song.mp3", size: 5, uuid: "file-id", chunks: 1 }
    },
    async downloadFileToLocal({ to }) {
      await writeFile(to, "audio")
    }
  }
  await downloadSingleFile(cloud, "link", "key", "", outDir)
  assert.deepEqual((await readdir(outDir)).sort(), ["song-1.mp3", "song.mp3"])
  assert.equal(await readFile(path.join(outDir, "song-1.mp3"), "utf8"), "audio")
})

test("SIGTERM removes the partial download before the helper exits", async t => {
  const outDir = await temporaryDirectory(t)
  const scriptDir = await temporaryDirectory(t)
  const helper = pathToFileURL(path.join(path.dirname(fileURLToPath(import.meta.url)), "index.mjs")).href
  const script = path.join(scriptDir, "stuck.mjs")
  await writeFile(script, `
import { writeFile } from "node:fs/promises"
import { downloadSingleFile, exitCleanlyOnSignals } from ${JSON.stringify(helper)}
exitCleanlyOnSignals()
const cloud = {
  async filePublicLinkInfo() { return { name: "song.mp3", size: 5, uuid: "file-id", chunks: 1 } },
  async downloadFileToLocal({ to }) {
    await writeFile(to, "par")
    console.log("started")
    await new Promise(() => setInterval(() => {}, 1000))
  }
}
await downloadSingleFile(cloud, "link", "key", "", process.argv[2])
`)
  const child = spawn(process.execPath, [script, outDir], { stdio: ["ignore", "pipe", "inherit"] })
  t.after(() => {
    if (child.exitCode === null && child.signalCode === null) child.kill("SIGKILL")
  })
  const exited = once(child, "exit", { signal: AbortSignal.timeout(10_000) })
  const lines = createInterface({ input: child.stdout })
  const [first] = await Promise.race([once(lines, "line"), exited])
  assert.equal(first, "started", "helper exited before the download started")
  assert.equal((await readdir(outDir)).length, 1)
  child.kill("SIGTERM")
  assert.deepEqual(await exited, [143, null])
  assert.deepEqual(await readdir(outDir), [])
})
