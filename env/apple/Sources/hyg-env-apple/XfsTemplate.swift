import Darwin
import Foundation

/// Sparse XFS v5 filesystem templates (`crc=1, reflink=1, bigtime=1, ftype=1`).
/// Generated via:
///   truncate -s <N>G empty-<N>g.xfs && mkfs.xfs -f -K -m crc=1,reflink=1,bigtime=1 empty-<N>g.xfs
/// Thin-provisioned on APFS (~352 KiB actual disk empty, ~106 MiB with Debian; grows on demand and shrinks via FITRIM).
enum XfsTemplate {
    static let supportedSizesGB: [UInt64] = [16, 64, 256]
    static let defaultSizeGB: UInt64 = 64
    private static let blockSize = 4096
    private static let recordSize = 8 + blockSize

    private static func rawDeflateBase64(forSizeGB sizeGB: UInt64) throws -> String {
        switch sizeGB {
        case 16: // 33 non-zero 4 KiB blocks (2185 bytes raw DEFLATE)
            return [
            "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",
            "1QfwnBuY9J0bGJyz9OkwOxAAAAAAADm+AQ=="
            ].joined()
        case 64: // 33 non-zero 4 KiB blocks (2184 bytes raw DEFLATE)
            return [
            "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",
            "AzjNDQy4zw30Tfr7FQe5gAAAAAAAyPFf"
            ].joined()
        case 256: // 33 non-zero 4 KiB blocks (2196 bytes raw DEFLATE)
            return [
            "7d19jBT1Hcfx3+4c9wS02/qHi0Z7BoukvdpNr9IYn/bu0qXbnnKFIKRaJEpTY6KxaotaIwsIyCEinHhw",
            "PBzyIAjl4XiQu0NAQlug0CoQ0yak0GJFIg+mUQ9pDduZndllGWan5y/d7X7h/UqGub3ju8f9PjPDzjew",
            "X6VsI2PD6pQKpT4uURcb89tjd1ffOeTg4h88teHsse/stj4XVKrU+XLC2Y939hPMLRBQ2U+XUBuXBa2a",
            "8uzn7VNRYYSV6uc8jDr726xfjOS4vyl/5a7H5rcMNNlbSl9z6219cGLQvxpy/Giw8q8dHLPXz/nF3gXP",
            "r2v606l9SWpLJk+b2/Fcx4fze3tl1Rbc9fc0fES6Pco/7srfOhcN56F1PiaSSLqP8/v3dN7rWsqSrPMl",
            "ICf/WIPPeay6391/2Pr5lX3NL3OuvRUcEZcGroAAAFyG7Ft/VVtXU2fd97leF5T79QFic89a91iVzmvD",
            "cPqeEAAAAAAAFKmqTB+g3qMPEPLrA6w53HAVfQAAAAAAAASJ2Lt4bV2NuQu4+gBhvz7Ar6JNQ1Xq/wRE",
            "b3PKPmNBAQAAAAAoYlF7F4t79gGq/PoADdeW3UwfAAAAAAAAQRrt3dCamPX/ApSrDzDQrw/QPXXgShYQ",
            "AAAAAABJ7Le0jt9Ve8q48N2tg9kPrvnjz1L7QW8d2W90/n50eu98udTjiS+ot3oLpQPaenl9TV38vv/K",
            "9fwJz/exTpDe/0r8roQygh4Hhmf+f4qk9z5PmX62knT+oV1nt36x/DPPPz7X+5jj/5H/gXB634P8M+d/",
            "Z9upyV8s/8zzTyD/fOdvD4fIFyv/siUPtGiWTyR/+fk/+cK4+zXLnyN/+fm3T/z19zXLJ5G//Pw/bB5b",
            "rVk+mfzl599//uO9NcunkH+ehQIFOw7e37Jkp2b58xwH8q8D1RuX/0OzfCr5y89/7NJV0zXLm8hffv7b",
            "Vq3V/fdj08hffv47nttwn2b5C+QvP//yaZuf1CyfTv7y8x82b8tXNMtfJH/5+be+vH2QZvkM8s+zqsL1",
            "AW5cfGaSZvlLHAfyrwMfrP54sWb5TPKXn/+bW5N7Nctnkb/8/H+5/t8nNcubyV9+/pULPuinWf4y+cvP",
            "f+es927XLJ9N/vLznzPhoxGa5a+Qv/z8fzz9xKOa5S3kn2eRwvUBWlbe0qFZPofjQP51YNSyO9o0y+eS",
            "v/z8e22q6dYsbyV/+fnv6/refs3yeeQvP/8Ns795vWb5fPKXn//Trd/W/RYLyF9+/tc19X9Is3wh+cvP",
            "//ikG+7ULG8j/zyLFq4P0DHzvgrN8kUcB/KvA79YeM+NmuWvkr/8/L/x4ojBmuWLyV9+/u+NHzZas3wJ",
            "+cvPf/6aIbM1y5eSv/z8h7/6o/Wa5cvIX37+X2offEiz/DXyl5//rm31n2uWLyf/PGssXB8gMLf5u5rl",
            "KzgO5F8Hdr/ScoVm+evkLz//5snzntYsX0n+8vP/ydS2n2qWryJ/+fl//bWJKzTLf0P+8vM/+fqUGZrl",
            "q8lffv6bO6cd0yxfQ/7y83/2jRk7NMvXkn+ejS5cH+APiV2PaZav4ziQfx0wZuwcrlneTv7y8x/Z9vat",
            "muXryV9+/jNf2nu1ZvkG8pef/+ntfz6tWb6R/OXnf8O6g3s0yzeRv/z8n1l0ZJFm+RvkLz//TWsPTdEs",
            "30z+efZo4foAjz/fe4hmeQfHgfzrQNeULz+oWd5J/vLz/3uLazJpz3WRv/z8B84pG6BZvoX85ec/YvPV",
            "BzXL3yR/+fkv7PjaJ5rlW8lffv6/W3HFAs3ybeQvP/8+y6/s0izfTv75FzK3kbFhdfZHzsB3F68cgkqV",
            "Ol9OJF3MzwWcF/3O0yXUxmVBq+aCWeF9KiqMsAp4vo+wkRx3/L/80d1zx81vGWiyt5S+5paaWflw9b5z",
            "OX40WPnXDo7Z65fJLaDOz3kPqPPz5APOOpaYJ3d3astxfDi/t5dyzaIvpCPJPWdIt0f5x135p07BdHZJ",
            "pLiP89LwiTtcS1mSdb4E5OQfa7D+vLn+vr1mzJBm57puXfPLnGtvBUfEpYErIAAAl2cTwLr7r62rqbNe",
            "B2a/LijPus/2eH0Y6Jv86mfmvjJ9LwgAAAAAAIpcVaYPUO/RBwj59QHe71jelz4AAAAAAACCROyb/Xht",
            "XY310NUHCPv1AR5a397JAgIAAAAAIEjU7gPE4p59gCq/PkDjyVsPsIAAAAAAAAjSaPcBhtbE6j36AAP9",
            "+gBjxq5+hAUEAAAAAECWKqU/L8Dn/YeLal7AvbWHjyrmBeSUNS8g2PN5AeO6U5sq3nkBkR2tt5Buj/KP",
            "u/JPnYKKeQG+8wLe7X9mqWspJc8LCOaaF7C79YFZ9nU9UWpuZeZmXnsTzAtgXgAAAJAqZPcBvOYFhPzn",
            "BQSPjnrwhPlasDJ9LwgAAAAAAIpcVaYPUO/RB/CbFxCs7PfXa+kDAAAAAAAgSMTuA3jNCwj5zwsIfmvX",
            "wX+ygAAAAAAACBK1+wBe8wJC/vMCglfOHdXKAgIAAAAAIEijfbPvNS8g5D8vINg/+PYAFhAAAAAAAEFG",
            "232Ac6e6tqnMe8Sn3iY++/3hVbpHYD1e99Y771zmqxa4uC+SEP8zmVv5SvNgeGQ4pwUAAAAAXMoiSn9u",
            "oPPlRLHPDXy4et85xdzAnLLmBho9nxuY7E5tqnjnBm49cN1VpNuj/OOu/FOnoGJuoO/cwDE3GQdcSyl5",
            "bqCRa27g3rLHyp3runXNL3OuvcwNZG4gAACQKmT3AbzmBob95wYaf3ni0yfMfWX6XhAAAAAAABS5qkwf",
            "oN6jD+A3N9CI1ETH0wcAAAAAAECQiN0H8JobGPafG2hsv/num1hAAAAAAAAEidp9AK+5gWH/uYHGpJ8f",
            "GsUCAgAAAAAgSKPdB/CaGxj2nxtotH/+w6MsIAAAAAAAcvwH"
            ].joined()
        default:
            throw CLIError("unsupported XFS --disk size \(sizeGB) GiB (supported: 16, 64, 256)")
        }
    }

    /// Materializes a fresh sparse XFS v5 (reflink=1) disk image of the requested virtual capacity.
    static func writeEmpty(sizeGB: UInt64 = defaultSizeGB, to path: String) throws {
        let b64 = try rawDeflateBase64(forSizeGB: sizeGB)
        guard let compressed = Data(base64Encoded: b64) else {
            throw CLIError("corrupt embedded XFS template (\(sizeGB) GiB)")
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

        let virtualBytes = Int64(sizeGB) * 1024 * 1024 * 1024
        guard Darwin.ftruncate(fd, off_t(virtualBytes)) == 0 else {
            throw CLIError("ftruncate(\(sizeGB)GiB) failed on \(path): errno \(errno)")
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
