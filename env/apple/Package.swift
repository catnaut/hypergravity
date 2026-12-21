// swift-tools-version: 6.2
import PackageDescription

let package = Package(
    name: "hyg-env-apple",
    platforms: [.macOS(.v15)],
    products: [
        .executable(name: "hyg-env-apple", targets: ["hyg-env-apple"])
    ],
    dependencies: [
        .package(url: "https://github.com/apple/containerization.git", exact: "0.60.1")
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
