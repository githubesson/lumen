import ExpoModulesCore
import Foundation

private struct Part: Record {
  @Field var disposition: String = ""
  @Field var type: String?
  @Field var uri: String?
  @Field var text: String?
}

// Stage the multipart body on disk. A small fixed buffer replaces the
// NSMutableData containing all file parts in React Native's iOS transport.
private func stage(_ parts: [Part], at file: URL, boundary: String) throws {
  let fm = FileManager.default
  guard fm.createFile(atPath: file.path, contents: nil) else { throw CocoaError(.fileWriteUnknown) }
  let output = try FileHandle(forWritingTo: file)
  defer { try? output.close() }
  let home = URL(fileURLWithPath: NSHomeDirectory()).resolvingSymlinksInPath().path + "/"
  for part in parts {
    let type = part.type ?? "application/octet-stream"
    guard !part.disposition.isEmpty,
          !(part.disposition + type).contains(where: { $0.isNewline }) else {
      throw URLError(.badURL)
    }
    var header = "--\(boundary)\r\nContent-Disposition: \(part.disposition)\r\n"
    if part.uri != nil { header += "Content-Type: \(type)\r\n" }
    try output.write(contentsOf: Data((header + "\r\n").utf8))
    if let uri = part.uri {
      guard let url = URL(string: uri), url.isFileURL,
            url.standardizedFileURL.resolvingSymlinksInPath().path.hasPrefix(home) else {
        throw CocoaError(.fileReadNoPermission)
      }
      let input = try FileHandle(forReadingFrom: url)
      defer { try? input.close() }
      while let data = try input.read(upToCount: 256 * 1024), !data.isEmpty {
        try Task.checkCancellation()
        try output.write(contentsOf: data)
      }
    } else {
      try output.write(contentsOf: Data((part.text ?? "").utf8))
    }
    try output.write(contentsOf: Data("\r\n".utf8))
  }
  try output.write(contentsOf: Data("--\(boundary)--\r\n".utf8))
  try output.synchronize()
}

private final class NoRedirect: NSObject, URLSessionTaskDelegate, @unchecked Sendable {
  func urlSession(_ session: URLSession, task: URLSessionTask,
                  willPerformHTTPRedirection response: HTTPURLResponse,
                  newRequest request: URLRequest,
                  completionHandler: @escaping (URLRequest?) -> Void) {
    // Never replay a file upload against a redirect target.
    completionHandler(nil)
  }
}

private struct TransferResult: Record {
  @Field var status: Int = 0
  @Field var contentType: String = ""
  @Field var retryAfter: String?
  @Field var text: String?
  @Field var file: String?
}

private func responseInfo(_ response: URLResponse) -> TransferResult {
  let http = response as? HTTPURLResponse
  let result = TransferResult()
  result.status = http?.statusCode ?? 0
  result.contentType = response.mimeType ?? ""
  result.retryAfter = http?.value(forHTTPHeaderField: "Retry-After")
  return result
}

private func transfer(_ raw: String, parts: [Part]) async throws -> TransferResult {
  guard let url = URL(string: raw), ["http", "https"].contains(url.scheme?.lowercased() ?? "") else {
    throw URLError(.badURL)
  }
  let fm = FileManager.default
  let dir = try fm.url(for: .cachesDirectory, in: .userDomainMask, appropriateFor: nil, create: true)
    .appendingPathComponent("media-transfers", isDirectory: true)
  try fm.createDirectory(at: dir, withIntermediateDirectories: true)
  let boundary = UUID().uuidString
  let body = dir.appendingPathComponent(boundary + ".multipart")
  defer { try? fm.removeItem(at: body) }
  var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 180)
  let delegate = NoRedirect()
  let session = URLSession(configuration: .default, delegate: delegate, delegateQueue: nil)
  defer { session.finishTasksAndInvalidate() }
  let temp: URL
  let response: URLResponse
  if parts.isEmpty {
    // Save to Files downloads go to a URLSession temporary file first.
    (temp, response) = try await session.download(for: request)
  } else {
    request.httpMethod = "POST"
    request.setValue("multipart/form-data; boundary=\(boundary)", forHTTPHeaderField: "Content-Type")
    try stage(parts, at: body, boundary: boundary)
    try Task.checkCancellation()
    if url.path.hasSuffix("/story-background") {
      // A stream-backed POST lets the download task write the MP4 response
      // directly to disk. The request body is never assembled in memory.
      let size = try body.resourceValues(forKeys: [.fileSizeKey]).fileSize ?? 0
      request.setValue(String(size), forHTTPHeaderField: "Content-Length")
      request.httpBodyStream = InputStream(url: body)
      (temp, response) = try await session.download(for: request)
    } else {
      // Library uploads return only the ordered JSON statuses.
      let (data, reply) = try await session.upload(for: request, fromFile: body)
      let result = responseInfo(reply)
      result.text = String(decoding: data, as: UTF8.self)
      return result
    }
  }
  defer { try? fm.removeItem(at: temp) }
  try Task.checkCancellation()
  let result = responseInfo(response)
  if (200...299).contains(result.status) && (parts.isEmpty || response.mimeType == "video/mp4") {
    let output = dir.appendingPathComponent(boundary + ".download")
    try fm.moveItem(at: temp, to: output)
    result.file = output.absoluteString
  } else {
    let reader = try FileHandle(forReadingFrom: temp)
    defer { try? reader.close() }
    result.text = String(decoding: try reader.read(upToCount: 4096) ?? Data(), as: UTF8.self)
  }
  return result
}

// Both bridge calls use the same lock so cancel can interrupt even a long
// staging pass. The asynchronous task owns its temporary files until settled.
private final class Transfers: @unchecked Sendable {
  private let lock = NSLock()
  private var running: [String: Task<Void, Never>] = [:]

  func start(id: String, url: String, parts: [Part], promise: Promise) {
    lock.lock()
    defer { lock.unlock() }
    running[id] = Task {
      defer { finish(id) }
      do {
        promise.resolve(try await transfer(url, parts: parts))
      } catch {
        promise.reject(error)
      }
    }
  }

  private func finish(_ id: String) {
    lock.lock()
    defer { lock.unlock() }
    running.removeValue(forKey: id)
  }

  func cancel(_ id: String?) {
    lock.lock()
    defer { lock.unlock() }
    if let id { running[id]?.cancel() }
    else { for task in running.values { task.cancel() } }
  }
}

public class LumenTransfersModule: Module {
  private let transfers = Transfers()
  public func definition() -> ModuleDefinition {
    Name("LumenTransfers")
    AsyncFunction("send") { (id: String, url: String, parts: [Part], promise: Promise) in
      self.transfers.start(id: id, url: url, parts: parts, promise: promise)
    }
    AsyncFunction("cancel") { (id: String) in self.transfers.cancel(id) }
    OnDestroy { self.transfers.cancel(nil) }
  }
}
