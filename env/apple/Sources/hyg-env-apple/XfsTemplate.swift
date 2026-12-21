import Darwin
import Foundation

/// Sparse 16 GiB XFS v5 filesystem template (`crc=1, reflink=1, bigtime=1, ftype=1`).
/// Generated via:
///   truncate -s 16G empty-16g.xfs && mkfs.xfs -f -K -m crc=1,reflink=1,bigtime=1 empty-16g.xfs
/// Stored as raw DEFLATE over 33 non-zero 4 KiB blocks (2190 bytes compressed).
enum XfsTemplate {
    static let virtualSizeBytes: Int64 = 16 * 1024 * 1024 * 1024
    private static let blockSize = 4096
    private static let recordSize = 8 + blockSize

    private static let rawDeflateBase64: String = [
    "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"
    ].joined()

    /// Materializes a fresh 16 GiB sparse XFS v5 (reflink=1) disk image (~352 KiB actual APFS usage).
    static func writeEmpty16GiB(to path: String) throws {
        guard let compressed = Data(base64Encoded: rawDeflateBase64) else {
            throw CLIError("corrupt embedded XFS template")
        }
        let decompressed = try (compressed as NSData).decompressed(using: .zlib) as Data
        guard decompressed.count % recordSize == 0 else {
            throw CLIError("invalid decompressed XFS template size: \(decompressed.count)")
        }

        let fd = Darwin.open(path, O_CREAT | O_TRUNC | O_WRONLY, 0o644)
        guard fd >= 0 else {
            throw CLIError("failed to create XFS image at \(path): errno \(errno)")
        }
        defer { Darwin.close(fd) }

        guard Darwin.ftruncate(fd, off_t(virtualSizeBytes)) == 0 else {
            throw CLIError("ftruncate(16GiB) failed on \(path): errno \(errno)")
        }

        try decompressed.withUnsafeBytes { raw in
            guard let base = raw.baseAddress else { return }
            let count = decompressed.count / recordSize
            for i in 0..<count {
                let rec = base.advanced(by: i * recordSize)
                var offsetLE: UInt64 = 0
                memcpy(&offsetLE, rec, 8)
                let offset = UInt64(littleEndian: offsetLE)
                let blockPtr = rec.advanced(by: 8)
                var written = 0
                while written < blockSize {
                    let n = Darwin.pwrite(fd, blockPtr.advanced(by: written), blockSize - written, off_t(offset) + off_t(written))
                    if n > 0 {
                        written += n
                    } else if n < 0 && errno == EINTR {
                        continue
                    } else {
                        throw CLIError("pwrite failed on \(path): errno \(errno)")
                    }
                }
            }
        }
    }
}
