load("//tools:defs.bzl", "go_binary")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_binary(
    name = "abi_gen_bin",
    srcs = ["main.go"],
    visibility = ["//:sandbox"],
)
