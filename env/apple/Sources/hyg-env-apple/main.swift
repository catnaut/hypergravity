import Containerization
import ContainerizationExtras
import ContainerizationOCI
import ContainerizationOS
import Darwin
import Dispatch
import Foundation

// MARK: - Raw non-TTY full-duplex stdio adapters (preserves JSON-RPC framing)

final class StdinReaderStream: ReaderStream, @unchecked Sendable {
    func stream() -> AsyncStream<Data> {
        AsyncStream { cont in
            DispatchQueue.global(qos: .userInitiated).async {
                var buf = [UInt8](repeating: 0, count: 65536)
                while true {
                    let n = Darwin.read(STDIN_FILENO, &buf, buf.count)
                    if n > 0 {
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

    func close() throws {}
}

// MARK: - CLI Options

struct MountSpec {
    let source: String
    let destination: String
    let readOnly: Bool
}

struct Options {
    var image: String = "docker.io/library/debian:bookworm-slim"
    var kernel: String?
    var initfs: String = "ghcr.io/apple/containerization/vminit:0.60.1"
    var storeDir: String = Options.defaultStoreDir()
    var cpus: Int = 2
    var memoryMB: UInt64 = 1024
    var cwd: String = "/workspace"
    var mounts: [MountSpec] = []
    var env: [String] = []
    var network: Bool = true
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
        hyg-env-apple — Ephemeral Linux microVM sandbox powered by Apple Containerization (Virtualization.framework)

        Usage:
          hyg-env-apple [options] -- <command> [args...]

        Options:
          --image <ref>           OCI image reference (default: docker.io/library/debian:bookworm-slim)
          --kernel <path>         Path to Linux arm64 vmlinux kernel (default: $HYPERGRAVITY_KERNEL or Apple container kernel)
          --initfs <ref>          vminit OCI image reference (default: ghcr.io/apple/containerization/vminit:0.60.1)
          --store <dir>           Image and APFS snapshot store directory (default: ~/.cache/hypergravity/apple-env)
          --cpus <n>              vCPU count (default: 2)
          --memory <MiB>          Memory limit in MiB (default: 1024)
          --mount <src:dst[:ro]>  Share host directory into guest via virtiofs (repeatable)
          --cwd <dir>             Initial working directory inside guest (default: /workspace)
          --env <K=V>             Guest environment variable (repeatable; host env is never forwarded)
          --no-net                Disable networking inside the microVM
          --rosetta               Enable Rosetta x86_64 emulation
          --init                  Run tiny init inside container for signal forwarding
          -h, --help              Show this help
        """
    }

    static func parse(_ args: [String]) throws -> Options {
        var opts = Options()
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
                guard let v = Int(raw), v > 0 else {
                    throw CLIError("invalid --cpus value: \(raw)")
                }
                opts.cpus = v
            case "--memory":
                let raw = try nextValue(arg)
                guard let v = UInt64(raw), v >= 128 else {
                    throw CLIError("invalid --memory value (MiB >= 128): \(raw)")
                }
                opts.memoryMB = v
            case "--cwd":
                opts.cwd = try nextValue(arg)
            case "--mount":
                let raw = try nextValue(arg)
                opts.mounts.append(try parseMount(raw))
            case "--env":
                opts.env.append(try nextValue(arg))
            case "--no-net":
                opts.network = false
            case "--rosetta":
                opts.rosetta = true
            case "--init":
                opts.useInit = true
            default:
                if arg.hasPrefix("-") {
                    throw CLIError("unknown flag: \(arg)")
                }
                opts.command = Array(args[i...])
                i = args.count
            }
            i += 1
        }
        guard !opts.command.isEmpty else {
            throw CLIError("missing command (pass `-- <command> [args...]`)")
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
}

struct CLIError: Error, CustomStringConvertible {
    let description: String
    init(_ msg: String) { self.description = msg }
}

func writeStderr(_ msg: String) {
    if let data = msg.data(using: .utf8) {
        try? FDWriter(fd: STDERR_FILENO).write(data)
    }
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

// MARK: - Main Entrypoint

@main
struct HygEnvApple {
    static func main() async {
        do {
            let opts = try Options.parse(Array(CommandLine.arguments.dropFirst()))
            let exitCode = try await runSandbox(opts)
            Darwin.exit(exitCode)
        } catch {
            writeStderr("hyg-env-apple: \(error)\n")
            Darwin.exit(1)
        }
    }

    static func runSandbox(_ opts: Options) async throws -> Int32 {
        let kernelPath = try resolveKernelPath(opts.kernel)
        let kernel = Kernel(
            path: URL(fileURLWithPath: kernelPath),
            platform: .linuxArm
        )

        let storeURL = URL(fileURLWithPath: opts.storeDir)
        let imageStore = try ImageStore(path: storeURL)
        let snapshots = try SnapshotManager(path: storeURL.appendingPathComponent("snapshots"))

        var network: (any Network)? = nil
        if opts.network {
            if #available(macOS 26.0, *) {
                network = try VmnetNetwork()
            } else {
                writeStderr("hyg-env-apple: warning: vmnet networking requires macOS 26+, continuing without network\n")
            }
        }

        var manager = try await ContainerManager(
            kernel: kernel,
            initfsReference: opts.initfs,
            imageStore: imageStore,
            network: network,
            rosetta: opts.rosetta,
            snapshots: snapshots
        )

        let image = try await manager.imageStore.get(reference: opts.image, pull: true)
        let containerID = "hyg-\(UUID().uuidString.prefix(12).lowercased())"

        let stdinStream = StdinReaderStream()
        let stdoutWriter = FDWriter(fd: STDOUT_FILENO)
        let stderrWriter = FDWriter(fd: STDERR_FILENO)

        let container = try await manager.create(
            containerID,
            image: image,
            networking: network != nil,
            vm: VMResources(
                cpus: opts.cpus,
                memoryInBytes: opts.memoryMB.mib() + VMResources.guestMemoryOverhead
            )
        ) { config in
            config.cpus = opts.cpus
            config.memoryInBytes = opts.memoryMB.mib()
            config.useInit = opts.useInit

            config.process.terminal = false
            config.process.stdin = stdinStream
            config.process.stdout = stdoutWriter
            config.process.stderr = stderrWriter
            config.process.arguments = opts.command
            config.process.workingDirectory = opts.cwd

            var envVars = [
                "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
                "HOME=/root",
                "TERM=dumb",
            ]
            envVars.append(contentsOf: opts.env)
            config.process.environmentVariables = envVars

            for m in opts.mounts {
                let mountOpts = m.readOnly ? ["ro"] : []
                config.mounts.append(
                    Containerization.Mount.share(
                        source: m.source,
                        destination: m.destination,
                        options: mountOpts
                    )
                )
            }

            if network != nil {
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

        defer {
            try? manager.delete(containerID)
        }

        // Handle SIGTERM / SIGINT cleanly so the microVM is always stopped and its RAM reclaimed.
        let sigStream = AsyncSignalHandler.create(notify: [SIGINT, SIGTERM])

        try await container.create()
        try await container.start()

        let status: ExitStatus = try await withThrowingTaskGroup(of: ExitStatus?.self) { group in
            group.addTask {
                for await _ in sigStream.signals {
                    try? await container.kill(.term)
                    break
                }
                return nil
            }
            group.addTask {
                return try await container.wait()
            }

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

        // Destroy the microVM immediately so 100% of allocated guest memory returns to macOS.
        try? await container.stop()
        return status.exitCode
    }
}
