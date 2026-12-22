import Containerization
import ContainerizationExtras
import ContainerizationOCI
import ContainerizationOS
import Darwin
import Dispatch
import Foundation
import Virtualization
import os

// MARK: - Beta: Virtio-Balloon Live Memory Reclamation (apple/containerization PR #1000)

final class ActivityHook: @unchecked Sendable {
    private let lock = OSAllocatedUnfairLock<(@Sendable () -> Void)?>(initialState: nil)

    func set(_ fn: (@Sendable () -> Void)?) {
        lock.withLock { $0 = fn }
    }

    func fire() {
        let fn = lock.withLock { $0 }
        fn?()
    }
}

struct ReclaimStats: Codable, Sendable {
    let beforeMB: Double
    let afterMB: Double
    let targetMB: Double
    let configuredMB: Double
    let anonMB: Double
    let diskBeforeMB: Double
    let diskAfterMB: Double
}

func allocatedDiskBytes(at path: String) -> UInt64 {
    var st = Darwin.stat()
    guard Darwin.lstat(path, &st) == 0 else { return 0 }
    return UInt64(max(0, st.st_blocks)) * 512
}

func alignUp1MiB(_ bytes: UInt64) -> UInt64 {
    let mib: UInt64 = 1 << 20
    return (bytes + mib - 1) & ~(mib - 1)
}

actor MemoryReclaimer {
    private let container: LinuxContainer
    private let rootfsPath: String
    private let configured: UInt64
    private let idleThresholdNanos: UInt64
    private var lastActivity: UInt64 = DispatchTime.now().uptimeNanoseconds
    private var inflated: Bool = false
    private var currentTarget: UInt64

    init(container: LinuxContainer, rootfsPath: String, idleReclaimS: UInt64) {
        self.container = container
        self.rootfsPath = rootfsPath
        let cfg = alignUp1MiB(container.vm.memoryInBytes)
        self.configured = cfg
        self.currentTarget = cfg
        self.idleThresholdNanos = idleReclaimS * 1_000_000_000
    }

    /// Called on every stdin byte / client request; immediately restores 100% RAM so commands never hit a latency cliff.
    func touch() async {
        lastActivity = DispatchTime.now().uptimeNanoseconds
        guard inflated else { return }
        inflated = false
        currentTarget = configured
        if let vm = try? await container.withVirtualMachineInstance({ $0 }) as? VZVirtualMachineInstance {
            try? await vm.setTargetVirtualMachineMemory(size: configured)
        }
    }

    /// Inflates the virtio-balloon to a safe working-set floor and trims freed rootfs blocks back to APFS.
    @discardableResult
    func reclaimNow(reason: String, waitForDrop: Bool = false) async throws -> ReclaimStats {
        let diskBefore = allocatedDiskBytes(at: rootfsPath)
        try? await container.filesystemOperation(operation: .trim, path: "/")
        let diskAfter = allocatedDiskBytes(at: rootfsPath)
        let mib: UInt64 = 1 << 20
        let beforeMem = (try? await container.statistics(categories: .memory))?.memory
        let before = beforeMem?.usageBytes ?? 0
        let anon = beforeMem?.anon ?? 0
        let kernelAndSlab = (beforeMem?.slabBytes ?? 0) + (beforeMem?.kernelStackBytes ?? 0)
        let minAllowed = alignUp1MiB(VZVirtualMachineConfiguration.minimumAllowedMemorySize)
        let desired = alignUp1MiB(max(minAllowed, anon + kernelAndSlab + 96 * mib))
        let target = min(configured, desired)

        if target < configured {
            guard let vm = try await container.withVirtualMachineInstance({ $0 }) as? VZVirtualMachineInstance else {
                throw CLIError("VM instance does not expose VZVirtualMachineInstance")
            }
            try await vm.setTargetVirtualMachineMemory(size: target)
            inflated = true
            currentTarget = target
        }

        var after = before
        if waitForDrop && target < configured {
            var stableCount = 0
            var prev = before
            for i in 0..<25 {
                try? await Task.sleep(for: .milliseconds(100))
                if let cur = (try? await container.statistics(categories: .memory))?.memory?.usageBytes {
                    after = cur
                    if i >= 4 && (prev >= cur ? prev - cur : cur - prev) < mib {
                        stableCount += 1
                        if stableCount >= 2 { break }
                    } else {
                        stableCount = 0
                    }
                    prev = cur
                }
            }
        }

        let toMB: (UInt64) -> Double = { Double($0) / Double(mib) }
        let res = ReclaimStats(
            beforeMB: (toMB(before) * 10).rounded() / 10,
            afterMB: (toMB(after) * 10).rounded() / 10,
            targetMB: (toMB(target) * 10).rounded() / 10,
            configuredMB: (toMB(configured) * 10).rounded() / 10,
            anonMB: (toMB(anon) * 10).rounded() / 10,
            diskBeforeMB: (toMB(diskBefore) * 10).rounded() / 10,
            diskAfterMB: (toMB(diskAfter) * 10).rounded() / 10
        )
        writeStderr(
            String(
                format: "hyg-env-apple: reclaim (%@) ram=%.1fM -> %.1fM (target=%.0fM, anon=%.1fM, max=%.0fM) disk=%.1fM -> %.1fM\n",
                reason, res.beforeMB, res.afterMB, res.targetMB, res.anonMB, res.configuredMB, res.diskBeforeMB, res.diskAfterMB
            )
        )
        return res
    }

    func checkIdle() async {
        guard !inflated else { return }
        let now = DispatchTime.now().uptimeNanoseconds
        guard now >= lastActivity && (now - lastActivity) >= idleThresholdNanos else { return }
        _ = try? await reclaimNow(reason: "idle", waitForDrop: false)
    }
}

// MARK: - Raw non-TTY full-duplex stdio / socket adapters

final class FDReaderStream: ReaderStream, @unchecked Sendable {
    let fd: Int32
    let initialData: Data
    let onActivity: (@Sendable () -> Void)?

    init(fd: Int32, initialData: Data = Data(), onActivity: (@Sendable () -> Void)? = nil) {
        self.fd = fd
        self.initialData = initialData
        self.onActivity = onActivity
    }

    func stream() -> AsyncStream<Data> {
        let fd = self.fd
        let initial = self.initialData
        let onActivity = self.onActivity
        return AsyncStream { cont in
            DispatchQueue.global(qos: .userInitiated).async {
                if !initial.isEmpty {
                    onActivity?()
                    cont.yield(initial)
                }
                var buf = [UInt8](repeating: 0, count: 65536)
                while true {
                    let n = Darwin.read(fd, &buf, buf.count)
                    if n > 0 {
                        onActivity?()
                        cont.yield(Data(bytes: buf, count: n))
                    } else if n == 0 {
                        break
                    } else if errno == EINTR {
                        continue
                    } else {
                        break
                    }
                }
                cont.finish()
            }
        }
    }
}

struct FDWriter: Writer {
    let fd: Int32

    func write(_ data: Data) throws {
        try writeAll(fd: fd, data: data)
    }

    func close() throws {}
}

func writeAll(fd: Int32, data: Data) throws {
    try data.withUnsafeBytes { raw in
        guard let base = raw.baseAddress else { return }
        var offset = 0
        while offset < raw.count {
            let n = Darwin.write(fd, base.advanced(by: offset), raw.count - offset)
            if n > 0 {
                offset += n
            } else if n < 0 && errno == EINTR {
                continue
            } else {
                throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
            }
        }
    }
}

func writeStderr(_ msg: String) {
    if let data = msg.data(using: .utf8) {
        try? writeAll(fd: STDERR_FILENO, data: data)
    }
}

// MARK: - Unix socket helpers for shared sandboxes

func makeUnixSockAddr(_ path: String) throws -> (sockaddr_un, socklen_t) {
    var addr = sockaddr_un()
    addr.sun_family = sa_family_t(AF_UNIX)
    let bytes = Array(path.utf8)
    let maxLen = MemoryLayout.size(ofValue: addr.sun_path)
    guard bytes.count < maxLen else {
        throw CLIError("Unix socket path exceeds \(maxLen - 1) bytes: \(path)")
    }
    withUnsafeMutablePointer(to: &addr.sun_path) { ptr in
        ptr.withMemoryRebound(to: CChar.self, capacity: maxLen) { dst in
            for i in 0..<bytes.count {
                dst[i] = CChar(bitPattern: bytes[i])
            }
            dst[bytes.count] = 0
        }
    }
    let len = socklen_t(MemoryLayout<sockaddr_un>.offset(of: \.sun_path)! + bytes.count + 1)
    return (addr, len)
}

func listenUnixSocket(at path: String) throws -> Int32 {
    _ = Darwin.unlink(path)
    let fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
    guard fd >= 0 else {
        throw CLIError("socket() failed: errno \(errno)")
    }
    var (addr, len) = try makeUnixSockAddr(path)
    let rc = withUnsafePointer(to: &addr) {
        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
            Darwin.bind(fd, $0, len)
        }
    }
    if rc != 0 {
        let e = errno
        Darwin.close(fd)
        throw CLIError("bind(\(path)) failed: errno \(e)")
    }
    _ = Darwin.chmod(path, 0o600)
    if Darwin.listen(fd, 32) != 0 {
        let e = errno
        Darwin.close(fd)
        _ = Darwin.unlink(path)
        throw CLIError("listen(\(path)) failed: errno \(e)")
    }
    return fd
}

func connectUnixSocket(at path: String) -> Int32? {
    let fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
    guard fd >= 0 else { return nil }
    guard let (rawAddr, len) = try? makeUnixSockAddr(path) else {
        Darwin.close(fd)
        return nil
    }
    var addr = rawAddr
    let rc = withUnsafePointer(to: &addr) {
        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
            Darwin.connect(fd, $0, len)
        }
    }
    if rc != 0 {
        Darwin.close(fd)
        return nil
    }
    return fd
}

func readFirstLine(fd: Int32, maxBytes: Int = 65536) -> (line: Data, remainder: Data)? {
    var acc = Data()
    var buf = [UInt8](repeating: 0, count: 4096)
    while acc.count < maxBytes {
        let n = Darwin.read(fd, &buf, buf.count)
        if n > 0 {
            acc.append(contentsOf: buf[0..<n])
            if let nl = acc.firstIndex(of: 0x0A) {
                let line = acc.subdata(in: 0..<nl)
                let rem = nl + 1 < acc.count ? acc.subdata(in: (nl + 1)..<acc.count) : Data()
                return (line, rem)
            }
        } else if n < 0 && errno == EINTR {
            continue
        } else {
            return nil
        }
    }
    return nil
}

// MARK: - Shared Sandbox Registry Metadata

struct SandboxInfo: Codable, Sendable {
    let name: String
    let pid: Int32
    let image: String
    let workspace: String
    let cpus: Int
    let memoryMB: UInt64
    let network: Bool
    let balloon: Bool
    let socketPath: String
    let startedAt: String
}

struct AttachRequest: Codable, Sendable {
    let action: String?
    let command: [String]
    let cwd: String
    let env: [String]

    init(action: String? = nil, command: [String] = [], cwd: String = "/workspace", env: [String] = []) {
        self.action = action
        self.command = command
        self.cwd = cwd
        self.env = env
    }
}

func validateSandboxName(_ raw: String) throws -> String {
    let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !trimmed.isEmpty, trimmed.count <= 48 else {
        throw CLIError("invalid sandbox name '\(raw)' (1-48 chars)")
    }
    for ch in trimmed {
        guard ch.isASCII && (ch.isLetter || ch.isNumber || ch == "-" || ch == "_" || ch == ".") else {
            throw CLIError("invalid sandbox name '\(raw)' (allowed: a-z, A-Z, 0-9, -, _, .)")
        }
    }
    guard trimmed != "." && trimmed != ".." else {
        throw CLIError("invalid sandbox name '\(raw)'")
    }
    return trimmed
}

func sandboxesDir(storeDir: String) throws -> URL {
    let candidate = URL(fileURLWithPath: storeDir).appendingPathComponent("sandboxes")
    // Ensure Unix socket paths stay well below macOS sun_path limit (104 bytes).
    let dir: URL
    if candidate.path.utf8.count + 56 < 100 {
        dir = candidate
    } else {
        dir = URL(fileURLWithPath: "/tmp/hyg-apple-sbx-\(Darwin.getuid())")
    }
    try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
    return dir
}

func tryAcquireExclusiveLock(at path: String) -> Int32? {
    // O_EXLOCK | O_NONBLOCK atomically opens and acquires a BSD flock exclusive lock on macOS.
    let fd = Darwin.open(path, O_CREAT | O_RDWR | O_EXLOCK | O_NONBLOCK, 0o600)
    return fd >= 0 ? fd : nil
}

func isProcessAlive(_ pid: Int32) -> Bool {
    guard pid > 0 else { return false }
    if Darwin.kill(pid, 0) == 0 { return true }
    return errno == EPERM
}

func listLiveSandboxes(storeDir: String) throws -> [SandboxInfo] {
    let dir = try sandboxesDir(storeDir: storeDir)
    let files = (try? FileManager.default.contentsOfDirectory(at: dir, includingPropertiesForKeys: nil)) ?? []
    let decoder = JSONDecoder()
    var live: [SandboxInfo] = []
    for file in files where file.pathExtension == "json" {
        guard let data = try? Data(contentsOf: file),
              let info = try? decoder.decode(SandboxInfo.self, from: data)
        else {
            try? FileManager.default.removeItem(at: file)
            continue
        }
        if isProcessAlive(info.pid), FileManager.default.fileExists(atPath: info.socketPath) {
            live.append(info)
        } else {
            // Prune stale metadata and socket from crashed/killed hosts.
            try? FileManager.default.removeItem(at: file)
            _ = Darwin.unlink(info.socketPath)
        }
    }
    return live.sorted { $0.name < $1.name }
}

// MARK: - CLI Options

struct MountSpec {
    let source: String
    let destination: String
    let readOnly: Bool
}

enum Mode {
    case run // Ephemeral single-session microVM
    case serve(name: String) // Long-lived shared microVM hosting exec over Unix socket
    case attach(name: String) // Attach stdio to named shared microVM (auto-spawns lazily if stopped)
    case list // Print JSON array of live shared sandboxes
    case stop(name: String) // Stop named shared microVM and reclaim 100% RAM/disk
    case reclaim(name: String) // Beta: trigger live virtio-balloon memory reclamation on a running shared microVM
}

struct Options {
    var mode: Mode = .run
    var image: String = "docker.io/library/debian:bookworm-slim"
    var kernel: String?
    var initfs: String = "ghcr.io/apple/containerization/vminit:0.60.1"
    var storeDir: String = Options.defaultStoreDir()
    var cpus: Int = 2
    var memoryMB: UInt64 = 1024
    var diskGB: UInt64 = XfsTemplate.defaultSizeGB
    var cwd: String = "/workspace"
    var mounts: [MountSpec] = []
    var env: [String] = []
    var network: Bool = true
    var fsType: String = "xfs"
    var balloon: Bool = false
    var idleReclaimS: UInt64 = 20
    var rosetta: Bool = false
    var useInit: Bool = false
    var command: [String] = []

    static func defaultStoreDir() -> String {
        let home = FileManager.default.homeDirectoryForCurrentUser
        return home.appendingPathComponent(".cache/hypergravity/apple-env").path
    }

    static func defaultKernelCandidates() -> [String] {
        var out: [String] = []
        if let envK = ProcessInfo.processInfo.environment["HYPERGRAVITY_KERNEL"], !envK.isEmpty {
            out.append(envK)
        }
        let home = FileManager.default.homeDirectoryForCurrentUser
        out.append(home.appendingPathComponent(".cache/hypergravity/apple-env/vmlinux").path)
        out.append(
            home.appendingPathComponent(
                "Library/Application Support/com.apple.container/kernels/default.kernel-arm64"
            ).path
        )
        return out
    }

    static func usage() -> String {
        """
        hyg-env-apple — Linux microVM sandbox powered by Apple Containerization (Virtualization.framework)

        Usage:
          hyg-env-apple [options] -- <command> [args...]             Run an ephemeral microVM (reclaims 100% RAM on exit)
          hyg-env-apple attach --name <id> [options] -- <cmd> ...    Attach stdio to a shared microVM (lazily booted if stopped)
          hyg-env-apple serve  --name <id> [options]                 Run a named shared microVM in foreground
          hyg-env-apple ls [--store <dir>]                           List running shared sandboxes (JSON)
          hyg-env-apple reclaim <id> [--store <dir>]                 Beta: reclaim unused RAM live via virtio-balloon
          hyg-env-apple stop <id> [--store <dir>]                    Stop a named shared microVM and reclaim 100% RAM

        Options:
          --name <id>             Shared sandbox name (for serve / attach)
          --image <ref>           OCI image reference (default: docker.io/library/debian:bookworm-slim)
          --kernel <path>         Path to Linux arm64 vmlinux kernel
          --initfs <ref>          vminit OCI image reference (default: ghcr.io/apple/containerization/vminit:0.60.1)
          --store <dir>           Image & APFS CoW snapshot store (default: ~/.cache/hypergravity/apple-env)
          --cpus <n>              vCPU count (default: 2)
          --memory <MiB>          Memory limit in MiB (default: 1024)
          --disk <GiB>            Sparse virtual disk cap in GiB (default: 64; XFS: 16|64|256)
          --mount <src:dst[:ro]>  Share host directory into guest via virtiofs (repeatable)
          --cwd <dir>             Working directory inside guest (default: /workspace)
          --env <K=V>             Guest environment variable (repeatable; host env is never forwarded)
          --no-net                Disable networking inside the microVM
          --fs <xfs|ext4>         Container root filesystem (default: xfs with CoW reflink)
          --balloon               Beta: auto-reclaim idle guest RAM via virtio-balloon
          --idle-reclaim-s <sec>  Beta: idle seconds before auto-reclaiming RAM (default: 20)
          --rosetta               Enable Rosetta x86_64 emulation
          --init                  Run tiny init inside container
          -h, --help              Show this help
        """
    }

    static func parse(_ rawArgs: [String]) throws -> Options {
        var opts = Options()
        var args = rawArgs
        var subcommand: String? = nil
        if let first = args.first, ["serve", "attach", "ls", "list", "stop", "reclaim"].contains(first) {
            subcommand = first
            args.removeFirst()
        }

        var nameOpt: String? = nil
        var targetPositional: String? = nil
        var i = 0
        while i < args.count {
            let arg = args[i]
            if arg == "--" {
                opts.command = Array(args[(i + 1)...])
                break
            }
            func nextValue(_ flag: String) throws -> String {
                i += 1
                guard i < args.count else {
                    throw CLIError("missing value for \(flag)")
                }
                return args[i]
            }
            switch arg {
            case "-h", "--help":
                writeStderr(Options.usage() + "\n")
                Darwin.exit(0)
            case "--name":
                nameOpt = try validateSandboxName(try nextValue(arg))
            case "--image":
                opts.image = try nextValue(arg)
            case "--kernel":
                opts.kernel = try nextValue(arg)
            case "--initfs":
                opts.initfs = try nextValue(arg)
            case "--store":
                opts.storeDir = try nextValue(arg)
            case "--cpus":
                let raw = try nextValue(arg)
                guard let v = Int(raw), v > 0 else { throw CLIError("invalid --cpus value: \(raw)") }
                opts.cpus = v
            case "--memory":
                let raw = try nextValue(arg)
                guard let v = UInt64(raw), v >= 128 else { throw CLIError("invalid --memory value (MiB >= 128): \(raw)") }
                opts.memoryMB = v
            case "--disk":
                let raw = try nextValue(arg)
                guard let v = UInt64(raw), v >= 4 else { throw CLIError("invalid --disk value (GiB >= 4): \(raw)") }
                opts.diskGB = v
            case "--cwd":
                opts.cwd = try nextValue(arg)
            case "--mount":
                opts.mounts.append(try parseMount(try nextValue(arg)))
            case "--env":
                opts.env.append(try nextValue(arg))
            case "--no-net":
                opts.network = false
            case "--fs":
                let raw = try nextValue(arg).lowercased()
                guard raw == "xfs" || raw == "ext4" else {
                    throw CLIError("invalid --fs value '\(raw)' (expected xfs or ext4)")
                }
                opts.fsType = raw
            case "--balloon":
                opts.balloon = true
            case "--idle-reclaim-s":
                let raw = try nextValue(arg)
                guard let v = UInt64(raw), v >= 1 else { throw CLIError("invalid --idle-reclaim-s value (>= 1): \(raw)") }
                opts.idleReclaimS = v
            case "--rosetta":
                opts.rosetta = true
            case "--init":
                opts.useInit = true
            default:
                if arg.hasPrefix("-") {
                    throw CLIError("unknown flag: \(arg)")
                }
                if (subcommand == "stop" || subcommand == "reclaim") && targetPositional == nil {
                    targetPositional = try validateSandboxName(arg)
                } else {
                    opts.command = Array(args[i...])
                    i = args.count
                }
            }
            i += 1
        }

        switch subcommand {
        case "ls", "list":
            opts.mode = .list
        case "stop":
            guard let target = targetPositional ?? nameOpt else {
                throw CLIError("usage: hyg-env-apple stop <name>")
            }
            opts.mode = .stop(name: target)
        case "reclaim":
            guard let target = targetPositional ?? nameOpt else {
                throw CLIError("usage: hyg-env-apple reclaim <name>")
            }
            opts.mode = .reclaim(name: target)
        case "serve":
            guard let name = nameOpt else {
                throw CLIError("serve requires --name <id>")
            }
            opts.mode = .serve(name: name)
        case "attach":
            guard let name = nameOpt else {
                throw CLIError("attach requires --name <id>")
            }
            guard !opts.command.isEmpty else {
                throw CLIError("attach requires `-- <command> [args...]`")
            }
            opts.mode = .attach(name: name)
        default:
            guard !opts.command.isEmpty else {
                throw CLIError("missing command (pass `-- <command> [args...]`)")
            }
            opts.mode = .run
        }
        return opts
    }

    private static func parseMount(_ raw: String) throws -> MountSpec {
        let parts = raw.split(separator: ":", omittingEmptySubsequences: false).map(String.init)
        guard parts.count == 2 || parts.count == 3 else {
            throw CLIError("invalid --mount format (expected src:dst or src:dst:ro): \(raw)")
        }
        let readOnly: Bool
        if parts.count == 3 {
            switch parts[2] {
            case "ro": readOnly = true
            case "rw", "": readOnly = false
            default: throw CLIError("invalid --mount mode '\(parts[2])' (expected ro or rw)")
            }
        } else {
            readOnly = false
        }
        let src = URL(fileURLWithPath: parts[0]).standardizedFileURL.path
        var isDir: ObjCBool = false
        guard FileManager.default.fileExists(atPath: src, isDirectory: &isDir), isDir.boolValue else {
            throw CLIError("virtiofs --mount source must be an existing directory: \(src)")
        }
        return MountSpec(source: src, destination: parts[1], readOnly: readOnly)
    }

    func serveArgs(name: String) -> [String] {
        var out = [
            "serve", "--name", name,
            "--image", image,
            "--initfs", initfs,
            "--store", storeDir,
            "--cpus", String(cpus),
            "--memory", String(memoryMB),
            "--disk", String(diskGB),
            "--cwd", cwd,
            "--fs", fsType,
        ]
        if let kernel { out.append(contentsOf: ["--kernel", kernel]) }
        if !network { out.append("--no-net") }
        if balloon {
            out.append("--balloon")
            out.append(contentsOf: ["--idle-reclaim-s", String(idleReclaimS)])
        }
        if rosetta { out.append("--rosetta") }
        if useInit { out.append("--init") }
        for m in mounts {
            out.append(contentsOf: ["--mount", "\(m.source):\(m.destination)\(m.readOnly ? ":ro" : "")"])
        }
        for e in env {
            out.append(contentsOf: ["--env", e])
        }
        return out
    }
}

struct CLIError: Error, CustomStringConvertible {
    let description: String
    init(_ msg: String) { self.description = msg }
}

func resolveKernelPath(_ explicit: String?) throws -> String {
    if let explicit {
        let path = URL(fileURLWithPath: explicit).standardizedFileURL.path
        guard FileManager.default.isReadableFile(atPath: path) else {
            throw CLIError("kernel not found or unreadable: \(path)")
        }
        return path
    }
    for candidate in Options.defaultKernelCandidates() {
        let resolved = URL(fileURLWithPath: candidate).resolvingSymlinksInPath().path
        if FileManager.default.isReadableFile(atPath: resolved) {
            return resolved
        }
    }
    throw CLIError(
        "Linux arm64 kernel not found. Pass --kernel <vmlinux>, set HYPERGRAVITY_KERNEL, or install via `container system kernel set --recommended`."
    )
}

func readHostNameservers() -> [String] {
    guard let text = try? String(contentsOfFile: "/etc/resolv.conf", encoding: .utf8) else {
        return ["1.1.1.1"]
    }
    let servers = text
        .split(separator: "\n")
        .compactMap { line -> String? in
            let parts = line.split(separator: " ", maxSplits: 1, omittingEmptySubsequences: true)
            guard parts.count == 2, parts[0] == "nameserver" else { return nil }
            return String(parts[1]).trimmingCharacters(in: .whitespaces)
        }
    return servers.isEmpty ? ["1.1.1.1"] : servers
}

func buildManager(_ opts: Options) async throws -> (ContainerManager, Bool) {
    let kernelPath = try resolveKernelPath(opts.kernel)
    let kernel = Kernel(path: URL(fileURLWithPath: kernelPath), platform: .linuxArm)
    let storeURL = URL(fileURLWithPath: opts.storeDir)
    let imageStore = try ImageStore(path: storeURL)

    var network: (any Network)? = nil
    if opts.network {
        if #available(macOS 26.0, *) {
            network = try VmnetNetwork()
        } else {
            writeStderr("hyg-env-apple: warning: vmnet networking requires macOS 26+, continuing without network\n")
        }
    }

    let manager = try await ContainerManager(
        kernel: kernel,
        initfsReference: opts.initfs,
        imageStore: imageStore,
        network: network,
        rosetta: opts.rosetta
    )
    return (manager, network != nil)
}

/// Unpacks an OCI image once to a sparse native XFS v5 (reflink=1) or ext4 snapshot and APFS-CoW clones it (<1ms).
func prepareCoWRootfs(
    manager: inout ContainerManager,
    storeDir: String,
    containerID: String,
    image: Containerization.Image,
    fsType: String,
    diskGB: UInt64
) async throws -> Containerization.Mount {
    let fm = FileManager.default
    let storeURL = URL(fileURLWithPath: storeDir)
    let snapDir = storeURL.appendingPathComponent("snapshots-cow")
    try fm.createDirectory(at: snapDir, withIntermediateDirectories: true)

    let digestKey = image.digest.replacingOccurrences(of: ":", with: "-")
    var activeFS = fsType
    if activeFS == "xfs" && !XfsTemplate.supportedSizesGB.contains(diskGB) {
        throw CLIError("unsupported XFS --disk size \(diskGB) GiB (supported: 16, 64, 256)")
    }
    var baseURL = snapDir.appendingPathComponent("\(digestKey)-\(diskGB)g.\(activeFS)")

    if !fm.fileExists(atPath: baseURL.path) {
        let lockPath = snapDir.appendingPathComponent("\(digestKey)-\(diskGB)g-\(activeFS).lock").path
        let lockFD = Darwin.open(lockPath, O_CREAT | O_RDWR | O_EXLOCK, 0o600)
        defer { if lockFD >= 0 { Darwin.close(lockFD) } }

        if !fm.fileExists(atPath: baseURL.path) {
            if activeFS == "xfs" {
                do {
                    try await buildXfsSnapshot(
                        manager: &manager,
                        storeURL: storeURL,
                        image: image,
                        destination: baseURL,
                        diskGB: diskGB
                    )
                } catch {
                    writeStderr("hyg-env-apple: warning: XFS snapshot build failed (\(error)); falling back to ext4\n")
                    activeFS = "ext4"
                    baseURL = snapDir.appendingPathComponent("\(digestKey)-\(diskGB)g.ext4")
                }
            }
            if activeFS == "ext4" && !fm.fileExists(atPath: baseURL.path) {
                let tmpURL = snapDir.appendingPathComponent("\(digestKey)-\(UUID().uuidString).tmp.ext4")
                defer { try? fm.removeItem(at: tmpURL) }
                let unpacker = EXT4Unpacker(capacityInBytes: diskGB.gib())
                _ = try await unpacker.unpack(image, for: .current, at: tmpURL)
                try fm.moveItem(at: tmpURL, to: baseURL)
            }
        }
    }

    let containerDir = storeURL.appendingPathComponent("containers").appendingPathComponent(containerID)
    try fm.createDirectory(at: containerDir, withIntermediateDirectories: true)
    let rootfsURL = containerDir.appendingPathComponent("rootfs.\(activeFS)")
    if Darwin.clonefile(baseURL.path, rootfsURL.path, 0) != 0 {
        try fm.copyItem(at: baseURL, to: rootfsURL)
    }
    return Containerization.Mount.block(format: activeFS, source: rootfsURL.path, destination: "/", options: [])
}

/// Converts an unpacked OCI image into a cached sparse XFS v5 (reflink=1) rootfs once via a helper microVM.
private func buildXfsSnapshot(
    manager: inout ContainerManager,
    storeURL: URL,
    image: Containerization.Image,
    destination: URL,
    diskGB: UInt64
) async throws {
    let fm = FileManager.default
    let convID = "hyg-mkxfs-\(UUID().uuidString.prefix(8).lowercased())"
    let convDir = storeURL.appendingPathComponent("containers").appendingPathComponent(convID)
    try fm.createDirectory(at: convDir, withIntermediateDirectories: true)
    defer { try? manager.delete(convID) }

    let tmpExt4 = convDir.appendingPathComponent("src.ext4")
    let unpacker = EXT4Unpacker(capacityInBytes: 8.gib())
    _ = try await unpacker.unpack(image, for: .current, at: tmpExt4)

    let tmpXfs = destination.deletingLastPathComponent()
        .appendingPathComponent("\(destination.lastPathComponent).\(UUID().uuidString).tmp")
    defer { try? fm.removeItem(at: tmpXfs) }
    try XfsTemplate.writeEmpty(sizeGB: diskGB, to: tmpXfs.path)

    let srcMount = Containerization.Mount.block(format: "ext4", source: tmpExt4.path, destination: "/", options: ["ro"])
    let dstMount = Containerization.Mount.block(format: "xfs", source: tmpXfs.path, destination: "/.hyg-xfs-dst", options: [])

    let copyScript = """
        for p in /*; do
          case "$p" in
            /proc|/sys|/dev|/run|/tmp|/.hyg-xfs-dst) ;;
            *) cp -a "$p" /.hyg-xfs-dst/ ;;
          esac
        done
        mkdir -p /.hyg-xfs-dst/proc /.hyg-xfs-dst/sys /.hyg-xfs-dst/dev /.hyg-xfs-dst/run /.hyg-xfs-dst/tmp /.hyg-xfs-dst/workspace /.hyg-xfs-dst/host
        chmod 1777 /.hyg-xfs-dst/tmp
        sync
        """

    let conv = try await manager.create(
        convID,
        image: image,
        rootfs: srcMount,
        networking: false,
        vm: VMResources(cpus: 2, memoryInBytes: 512.mib() + VMResources.guestMemoryOverhead)
    ) { config in
        config.cpus = 2
        config.memoryInBytes = 512.mib()
        config.process.terminal = false
        config.process.workingDirectory = "/"
        config.process.environmentVariables = ["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"]
        config.process.arguments = ["/bin/sh", "-e", "-c", copyScript]
        config.mounts.append(dstMount)
    }

    try await conv.create()
    try await conv.start()
    let status = try await conv.wait()
    try await conv.stop()

    guard status.exitCode == 0 else {
        throw CLIError("XFS rootfs conversion exited with status \(status.exitCode)")
    }
    try fm.moveItem(at: tmpXfs, to: destination)
}

func configureContainerBase(
    _ config: inout LinuxContainer.Configuration,
    containerID: String,
    opts: Options,
    hasNetwork: Bool
) {
    config.cpus = opts.cpus
    config.memoryInBytes = opts.memoryMB.mib()
    config.useInit = opts.useInit
    config.process.terminal = false
    config.process.workingDirectory = opts.cwd

    var envVars = [
        "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
        "HOME=/root",
        "TERM=dumb",
    ]
    envVars.append(contentsOf: opts.env)
    config.process.environmentVariables = envVars

    for m in opts.mounts {
        config.mounts.append(
            Containerization.Mount.share(
                source: m.source,
                destination: m.destination,
                options: m.readOnly ? ["ro"] : []
            )
        )
    }

    if hasNetwork {
        var hosts = Hosts.default
        if #available(macOS 26.0, *) {
            config.dns = DNS(nameservers: readHostNameservers())
            if let iface = config.interfaces.first {
                hosts.entries.append(
                    Hosts.Entry(
                        ipAddress: iface.ipv4Address.address.description,
                        hostnames: [containerID]
                    )
                )
            }
        }
        config.hosts = hosts
    }
}

// MARK: - Main Entrypoint

@main
struct HygEnvApple {
    static func main() async {
        _ = Darwin.signal(SIGPIPE, SIG_IGN)
        do {
            let opts = try Options.parse(Array(CommandLine.arguments.dropFirst()))
            let exitCode: Int32
            switch opts.mode {
            case .run:
                exitCode = try await runEphemeral(opts)
            case .serve(let name):
                exitCode = try await serveShared(name: name, opts: opts)
            case .attach(let name):
                exitCode = try await attachShared(name: name, opts: opts)
            case .list:
                exitCode = try runList(opts)
            case .stop(let name):
                exitCode = try await runStop(name: name, opts: opts)
            case .reclaim(let name):
                exitCode = try runReclaim(name: name, opts: opts)
            }
            Darwin.exit(exitCode)
        } catch {
            writeStderr("hyg-env-apple: \(error)\n")
            Darwin.exit(1)
        }
    }

    // MARK: 1. Ephemeral per-session microVM

    static func runEphemeral(_ opts: Options) async throws -> Int32 {
        var (manager, hasNetwork) = try await buildManager(opts)
        let image = try await manager.imageStore.get(reference: opts.image, pull: true)
        let containerID = "hyg-\(UUID().uuidString.prefix(12).lowercased())"

        let activityHook = ActivityHook()
        let stdinStream = FDReaderStream(fd: STDIN_FILENO, onActivity: { activityHook.fire() })
        let stdoutWriter = FDWriter(fd: STDOUT_FILENO)
        let stderrWriter = FDWriter(fd: STDERR_FILENO)

        let rootfs = try await prepareCoWRootfs(
            manager: &manager,
            storeDir: opts.storeDir,
            containerID: containerID,
            image: image,
            fsType: opts.fsType,
            diskGB: opts.diskGB
        )

        let container = try await manager.create(
            containerID,
            image: image,
            rootfs: rootfs,
            networking: hasNetwork,
            vm: VMResources(cpus: opts.cpus, memoryInBytes: opts.memoryMB.mib() + VMResources.guestMemoryOverhead)
        ) { config in
            configureContainerBase(&config, containerID: containerID, opts: opts, hasNetwork: hasNetwork)
            config.process.stdin = stdinStream
            config.process.stdout = stdoutWriter
            config.process.stderr = stderrWriter
            config.process.arguments = opts.command
        }

        defer { try? manager.delete(containerID) }
        let sigStream = AsyncSignalHandler.create(notify: [SIGINT, SIGTERM])
        let usr1Stream = AsyncSignalHandler.create(notify: [SIGUSR1])

        try await container.create()
        try await container.start()

        let reclaimer = MemoryReclaimer(container: container, rootfsPath: rootfs.source, idleReclaimS: opts.idleReclaimS)
        activityHook.set { Task { await reclaimer.touch() } }
        let idleTask: Task<Void, Never>? = opts.balloon
            ? Task {
                let intervalMs = max(1000, min(5000, (opts.idleReclaimS * 1000) / 2))
                while !Task.isCancelled {
                    try? await Task.sleep(for: .milliseconds(intervalMs))
                    if Task.isCancelled { break }
                    await reclaimer.checkIdle()
                }
            }
            : nil
        let usr1Task = Task {
            for await _ in usr1Stream.signals {
                _ = try? await reclaimer.reclaimNow(reason: "sigusr1", waitForDrop: true)
            }
        }
        defer {
            idleTask?.cancel()
            usr1Task.cancel()
        }

        let status: ExitStatus = try await withThrowingTaskGroup(of: ExitStatus?.self) { group in
            group.addTask {
                for await _ in sigStream.signals {
                    try? await container.kill(.term)
                    break
                }
                return nil
            }
            group.addTask { try await container.wait() }
            var result = ExitStatus(exitCode: 0)
            for try await item in group {
                if let exited = item {
                    result = exited
                    group.cancelAll()
                    break
                }
            }
            return result
        }

        try? await container.stop()
        return status.exitCode
    }

    // MARK: 2. Shared named microVM server (`serve`)

    static func serveShared(name: String, opts: Options) async throws -> Int32 {
        let dir = try sandboxesDir(storeDir: opts.storeDir)
        let lockPath = dir.appendingPathComponent("\(name).lock").path
        let sockPath = dir.appendingPathComponent("\(name).sock").path
        let metaURL = dir.appendingPathComponent("\(name).json")

        guard let lockFD = tryAcquireExclusiveLock(at: lockPath) else {
            throw CLIError("shared sandbox '\(name)' is already starting or running")
        }
        defer { Darwin.close(lockFD) }

        var (manager, hasNetwork) = try await buildManager(opts)
        let image = try await manager.imageStore.get(reference: opts.image, pull: true)
        let containerID = "hyg-shared-\(name)-\(UUID().uuidString.prefix(6).lowercased())"

        let rootfs = try await prepareCoWRootfs(
            manager: &manager,
            storeDir: opts.storeDir,
            containerID: containerID,
            image: image,
            fsType: opts.fsType,
            diskGB: opts.diskGB
        )

        let container = try await manager.create(
            containerID,
            image: image,
            rootfs: rootfs,
            networking: hasNetwork,
            vm: VMResources(cpus: opts.cpus, memoryInBytes: opts.memoryMB.mib() + VMResources.guestMemoryOverhead)
        ) { config in
            configureContainerBase(&config, containerID: containerID, opts: opts, hasNetwork: hasNetwork)
            config.process.arguments = ["/bin/sh", "-c", "trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done"]
        }

        defer {
            try? FileManager.default.removeItem(at: metaURL)
            _ = Darwin.unlink(sockPath)
            try? manager.delete(containerID)
        }

        try await container.create()
        try await container.start()

        let reclaimer = MemoryReclaimer(container: container, rootfsPath: rootfs.source, idleReclaimS: opts.idleReclaimS)
        let idleTask: Task<Void, Never>? = opts.balloon
            ? Task {
                let intervalMs = max(1000, min(5000, (opts.idleReclaimS * 1000) / 2))
                while !Task.isCancelled {
                    try? await Task.sleep(for: .milliseconds(intervalMs))
                    if Task.isCancelled { break }
                    await reclaimer.checkIdle()
                }
            }
            : nil
        defer { idleTask?.cancel() }

        let wsMount = opts.mounts.first(where: { $0.destination == "/host" })?.source
            ?? opts.mounts.first(where: { $0.destination == opts.cwd })?.source
            ?? ""
        let info = SandboxInfo(
            name: name,
            pid: Darwin.getpid(),
            image: opts.image,
            workspace: wsMount,
            cpus: opts.cpus,
            memoryMB: opts.memoryMB,
            network: hasNetwork,
            balloon: opts.balloon,
            socketPath: sockPath,
            startedAt: ISO8601DateFormatter().string(from: Date())
        )
        let encoded = try JSONEncoder().encode(info)
        try encoded.write(to: metaURL, options: .atomic)

        let listenFD = try listenUnixSocket(at: sockPath)
        let listenFlags = Darwin.fcntl(listenFD, F_GETFL)
        _ = Darwin.fcntl(listenFD, F_SETFL, listenFlags | O_NONBLOCK)

        let sigStream = AsyncSignalHandler.create(notify: [SIGINT, SIGTERM])

        // Non-blocking kqueue accept loop so SIGTERM wakes cleanly without macOS close-vs-accept hangs.
        let acceptSource = DispatchSource.makeReadSource(
            fileDescriptor: listenFD,
            queue: DispatchQueue.global(qos: .userInitiated)
        )
        acceptSource.setEventHandler {
            while true {
                let clientFD = Darwin.accept(listenFD, nil, nil)
                if clientFD >= 0 {
                    // On macOS, accepted sockets inherit O_NONBLOCK from listenFD; restore blocking I/O.
                    let cflags = Darwin.fcntl(clientFD, F_GETFL)
                    _ = Darwin.fcntl(clientFD, F_SETFL, cflags & ~O_NONBLOCK)
                    Task.detached {
                        await handleSharedClient(
                            clientFD: clientFD,
                            container: container,
                            baseEnv: opts.env,
                            reclaimer: reclaimer
                        )
                    }
                } else if errno == EINTR {
                    continue
                } else {
                    break
                }
            }
        }
        acceptSource.setCancelHandler {
            Darwin.close(listenFD)
        }
        acceptSource.resume()

        for await _ in sigStream.signals {
            break
        }
        acceptSource.cancel()

        try? await container.kill(.term)
        try? await container.stop()
        return 0
    }

    static func handleSharedClient(
        clientFD: Int32,
        container: LinuxContainer,
        baseEnv: [String],
        reclaimer: MemoryReclaimer
    ) async {
        defer { Darwin.close(clientFD) }
        guard let (line, remainder) = readFirstLine(fd: clientFD),
              let req = try? JSONDecoder().decode(AttachRequest.self, from: line)
        else {
            return
        }

        if req.action == "reclaim" {
            do {
                let stats = try await reclaimer.reclaimNow(reason: "manual", waitForDrop: true)
                var out = try JSONEncoder().encode(stats)
                out.append(0x0A)
                try? writeAll(fd: clientFD, data: out)
            } catch {
                let msg = "{\"error\":\"\(error)\"}\n"
                try? writeAll(fd: clientFD, data: Data(msg.utf8))
            }
            return
        }

        guard !req.command.isEmpty else { return }
        await reclaimer.touch()

        let execID = "exec-\(UUID().uuidString.prefix(10).lowercased())"
        let reader = FDReaderStream(fd: clientFD, initialData: remainder, onActivity: {
            Task { await reclaimer.touch() }
        })
        let stdoutWriter = FDWriter(fd: clientFD)
        let stderrWriter = FDWriter(fd: STDERR_FILENO)

        do {
            let proc = try await container.exec(execID) { config in
                config.terminal = false
                config.arguments = req.command
                config.workingDirectory = req.cwd.isEmpty ? "/workspace" : req.cwd
                var envVars = [
                    "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
                    "HOME=/root",
                    "TERM=dumb",
                ]
                envVars.append(contentsOf: baseEnv)
                envVars.append(contentsOf: req.env)
                config.environmentVariables = envVars
                config.stdin = reader
                config.stdout = stdoutWriter
                config.stderr = stderrWriter
            }
            try await proc.start()
            _ = try? await proc.wait()
            try? await proc.delete()
        } catch {
            writeStderr("hyg-env-apple: shared exec failed: \(error)\n")
        }
    }

    // MARK: 3. Attach stdio to shared microVM (auto-spawning `serve` lazily if needed)

    static func attachShared(name: String, opts: Options) async throws -> Int32 {
        let dir = try sandboxesDir(storeDir: opts.storeDir)
        let lockPath = dir.appendingPathComponent("\(name).lock").path
        let sockPath = dir.appendingPathComponent("\(name).sock").path
        let logURL = dir.appendingPathComponent("\(name).log")

        var sockFD = connectUnixSocket(at: sockPath)
        if sockFD == nil {
            var spawnedProc: Foundation.Process? = nil
            // Only spawn a new `serve` if no other process holds the sandbox lock.
            if let probeFD = tryAcquireExclusiveLock(at: lockPath) {
                Darwin.close(probeFD)
                _ = Darwin.unlink(sockPath)
                let selfPath = URL(fileURLWithPath: CommandLine.arguments[0]).standardizedFileURL.path
                let proc = Foundation.Process()
                proc.executableURL = URL(fileURLWithPath: selfPath)
                proc.arguments = opts.serveArgs(name: name)
                proc.standardInput = FileHandle.nullDevice
                FileManager.default.createFile(atPath: logURL.path, contents: nil, attributes: [.posixPermissions: 0o600])
                let logFH = try FileHandle(forWritingTo: logURL)
                logFH.seekToEndOfFile()
                proc.standardOutput = logFH
                proc.standardError = logFH
                try proc.run()
                try? logFH.close()
                spawnedProc = proc
            }

            // Wait up to 60s (covers first-time OCI image pull + APFS snapshot unpack; ~400ms when cached).
            for _ in 0..<1200 {
                if let fd = connectUnixSocket(at: sockPath) {
                    sockFD = fd
                    break
                }
                if let proc = spawnedProc, !proc.isRunning {
                    // Another concurrent `serve` may have won the lock race and is still booting.
                    if let probeFD = tryAcquireExclusiveLock(at: lockPath) {
                        Darwin.close(probeFD)
                        let tail = (try? String(contentsOf: logURL, encoding: .utf8))?.suffix(1024) ?? ""
                        throw CLIError("shared sandbox '\(name)' failed to start: \(tail)")
                    }
                    spawnedProc = nil
                }
                try await Task.sleep(for: .milliseconds(50))
            }
        }

        guard let fd = sockFD else {
            throw CLIError("timed out waiting for shared sandbox '\(name)'")
        }
        defer { Darwin.close(fd) }

        let req = AttachRequest(command: opts.command, cwd: opts.cwd, env: opts.env)
        var header = try JSONEncoder().encode(req)
        header.append(0x0A)
        try writeAll(fd: fd, data: header)

        // Pump STDIN -> socket in the background; return immediately when remote stdout closes.
        DispatchQueue.global(qos: .userInitiated).async {
            var buf = [UInt8](repeating: 0, count: 65536)
            while true {
                let n = Darwin.read(STDIN_FILENO, &buf, buf.count)
                if n > 0 {
                    if (try? writeAll(fd: fd, data: Data(bytes: buf, count: n))) == nil {
                        break
                    }
                } else if n == 0 {
                    _ = Darwin.shutdown(fd, SHUT_WR)
                    break
                } else if errno == EINTR {
                    continue
                } else {
                    break
                }
            }
        }

        await withCheckedContinuation { (cont: CheckedContinuation<Void, Never>) in
            DispatchQueue.global(qos: .userInitiated).async {
                var buf = [UInt8](repeating: 0, count: 65536)
                while true {
                    let n = Darwin.read(fd, &buf, buf.count)
                    if n > 0 {
                        if (try? writeAll(fd: STDOUT_FILENO, data: Data(bytes: buf, count: n))) == nil {
                            break
                        }
                    } else if n == 0 {
                        break
                    } else if errno == EINTR {
                        continue
                    } else {
                        break
                    }
                }
                cont.resume()
            }
        }
        return 0
    }

    // MARK: 4. List & Stop shared sandboxes

    static func runList(_ opts: Options) throws -> Int32 {
        let live = try listLiveSandboxes(storeDir: opts.storeDir)
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        var data = try encoder.encode(live)
        data.append(0x0A)
        try writeAll(fd: STDOUT_FILENO, data: data)
        return 0
    }

    static func runStop(name: String, opts: Options) async throws -> Int32 {
        let dir = try sandboxesDir(storeDir: opts.storeDir)
        let metaURL = dir.appendingPathComponent("\(name).json")
        let sockPath = dir.appendingPathComponent("\(name).sock").path
        guard let data = try? Data(contentsOf: metaURL),
              let info = try? JSONDecoder().decode(SandboxInfo.self, from: data)
        else {
            _ = Darwin.unlink(sockPath)
            writeStderr("hyg-env-apple: shared sandbox '\(name)' is not running\n")
            return 1
        }
        if isProcessAlive(info.pid) {
            _ = Darwin.kill(info.pid, SIGTERM)
            for _ in 0..<100 {
                if !isProcessAlive(info.pid) { break }
                try await Task.sleep(for: .milliseconds(50))
            }
            if isProcessAlive(info.pid) {
                _ = Darwin.kill(info.pid, SIGKILL)
            }
        }
        try? FileManager.default.removeItem(at: metaURL)
        _ = Darwin.unlink(sockPath)
        return 0
    }

    static func runReclaim(name: String, opts: Options) throws -> Int32 {
        let dir = try sandboxesDir(storeDir: opts.storeDir)
        let sockPath = dir.appendingPathComponent("\(name).sock").path
        guard let fd = connectUnixSocket(at: sockPath) else {
            writeStderr("hyg-env-apple: shared sandbox '\(name)' is not running\n")
            return 1
        }
        defer { Darwin.close(fd) }

        var payload = try JSONEncoder().encode(AttachRequest(action: "reclaim"))
        payload.append(0x0A)
        try writeAll(fd: fd, data: payload)

        guard let (line, _) = readFirstLine(fd: fd) else {
            throw CLIError("no reply from shared sandbox '\(name)'")
        }
        if let stats = try? JSONDecoder().decode(ReclaimStats.self, from: line) {
            let msg = String(
                format: "reclaimed '%@': guest %.1f MiB -> %.1f MiB (balloon target %.0f MiB / %.0f MiB, anon %.1f MiB) | disk %.1f MiB -> %.1f MiB\n",
                name, stats.beforeMB, stats.afterMB, stats.targetMB, stats.configuredMB, stats.anonMB, stats.diskBeforeMB, stats.diskAfterMB
            )
            try writeAll(fd: STDOUT_FILENO, data: Data(msg.utf8))
            return 0
        }
        var raw = line
        raw.append(0x0A)
        try writeAll(fd: STDOUT_FILENO, data: raw)
        return 1
    }
}
