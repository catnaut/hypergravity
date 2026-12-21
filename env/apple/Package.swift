// swift-tools-version: 6.2
import PackageDescription

let package = Package(
    name: "hyg-env-apple",
    platforms: [.macOS(.v15)],
    products: [
        .executable(name: "hyg-env-apple", targets: ["hyg-env-apple"])
    ],
    dependencies: [
        // Experimental beta: upstream apple/containerization PR #1000 (virtio-balloon live memory reclamation).
        .package(url: "https://github.com/JaewonHur/containerization.git", revision: "408d35f4022a329afb8a51fc5e113bb7d44dce49")
    ],
    targets: [
        .executableTarget(
            name: "hyg-env-apple",
            dependencies: [
                .product(name: "Containerization", package: "containerization"),
                .product(name: "ContainerizationExtras", package: "containerization"),
                .product(name: "ContainerizationOCI", package: "containerization"),
                .product(name: "ContainerizationOS", package: "containerization"),
            ]
        )
    ]
)
