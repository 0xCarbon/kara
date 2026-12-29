load("@rules_shell//shell:sh_test.bzl", "sh_test")
load("//tools:defs.bzl", "go_library", "go_test")
load("//tools/go_generics:defs.bzl", "go_template_instance")

package(
    default_applicable_licenses = ["//:license"],
    default_visibility = ["//visibility:public"],
    licenses = ["notice"],
)

go_template_instance(
    name = "control_fd_refs",
    out = "control_fd_refs.go",
    package = "lisafs",
    prefix = "controlFD",
    template = "//pkg/refs:refs_template",
    types = {
        "T": "ControlFD",
    },
)

go_template_instance(
    name = "open_fd_refs",
    out = "open_fd_refs.go",
    package = "lisafs",
    prefix = "openFD",
    template = "//pkg/refs:refs_template",
    types = {
        "T": "OpenFD",
    },
)

go_template_instance(
    name = "bound_socket_fd_refs",
    out = "bound_socket_fd_refs.go",
    package = "lisafs",
    prefix = "boundSocketFD",
    template = "//pkg/refs:refs_template",
    types = {
        "T": "BoundSocketFD",
    },
)

go_template_instance(
    name = "node_fd_refs",
    out = "node_fd_refs.go",
    package = "lisafs",
    prefix = "node",
    template = "//pkg/refs:refs_template",
    types = {
        "T": "Node",
    },
)

go_template_instance(
    name = "control_fd_list",
    out = "control_fd_list.go",
    package = "lisafs",
    prefix = "controlFD",
    template = "//pkg/ilist:generic_list",
    types = {
        "Element": "*ControlFD",
        "Linker": "*ControlFD",
    },
)

go_template_instance(
    name = "open_fd_list",
    out = "open_fd_list.go",
    package = "lisafs",
    prefix = "openFD",
    template = "//pkg/ilist:generic_list",
    types = {
        "Element": "*OpenFD",
        "Linker": "*OpenFD",
    },
)

go_library(
    name = "lisafs",
    srcs = [
        "bound_socket_fd_refs.go",
        "channel.go",
        "client.go",
        "client_file.go",
        "communicator.go",
        "connection.go",
        "control_fd_list.go",
        "control_fd_refs.go",
        "fd.go",
        "handlers.go",
        "lisafs.go",
        "message.go",
        "node.go",
        "node_fd_refs.go",
        "open_fd_list.go",
        "open_fd_refs.go",
        "sample_message.go",
        "server.go",
        "sock.go",
        "statx.go",
    ],
    marshal = True,
    deps = [
        "//pkg/abi/linux",
        "//pkg/atomicbitops",
        "//pkg/context",
        "//pkg/errors",
        "//pkg/errors/linuxerr",
        "//pkg/fdchannel",
        "//pkg/flipcall",
        "//pkg/fspath",
        "//pkg/gomaxprocs",
        "//pkg/hostarch",
        "//pkg/log",
        "//pkg/marshal/primitive",
        "//pkg/p9",
        "//pkg/refs",
        "//pkg/sync",
        "//pkg/unet",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)

go_test(
    name = "sock_test",
    size = "small",
    srcs = ["sock_test.go"],
    embed = [":lisafs"],
    deps = [
        "//pkg/marshal",
        "//pkg/rand",
        "//pkg/sync",
        "//pkg/unet",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)

go_test(
    name = "connection_test",
    size = "small",
    srcs = ["connection_test.go"],
    deps = [
        ":lisafs",
        "//pkg/abi/linux",
        "//pkg/context",
        "//pkg/sync",
        "//pkg/unet",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)

go_test(
    name = "fd_test",
    size = "small",
    srcs = ["fd_test.go"],
    embed = [":lisafs"],
    deps = ["//pkg/abi/linux"],
)

go_test(
    name = "node_test",
    size = "small",
    srcs = ["node_test.go"],
    embed = [":lisafs"],
)


# golden_corpus exposes the ABI golden vectors (real go_marshal outputs) for
# the conformance test, the fuzz seed corpus, and the testsuite wire replay.
filegroup(
    name = "golden_corpus",
    srcs = glob(["testdata/golden/*.bin"]),
    visibility = ["//visibility:public"],
)

exports_files(
    [
        "ABI.md",
        "message.go",
    ],
    visibility = ["//visibility:public"],
)

go_test(
    name = "abi_conformance_test",
    size = "small",
    srcs = ["abi_conformance_test.go"],
    data = [
        ":ABI.md",
        ":golden_corpus",
        ":message.go",
    ],
    library = ":lisafs",
    deps = [
        "//pkg/abi/linux",
        "//pkg/flipcall",
        "//pkg/marshal/primitive",
        "//pkg/unet",
        "@org_golang_x_sys//unix:go_default_library",
    ],
)


go_test(
    name = "fuzz_test",
    size = "medium",
    srcs = ["fuzz_test.go"],
    data = [":golden_corpus"],
    library = ":lisafs",
    deps = [
        "//pkg/abi/linux",
        "//pkg/lisafs/testsupport",
        "//pkg/unet",
    ],
)

# plain_go_import_test proves that the plain-Go external-consumer surface
# (pkg/lisafs, pkg/flipcall, pkg/fdchannel via the synthetic `go` branch
# archive) builds and vets outside the repository. See the script header for
# the environment it expects (a `go` toolchain on PATH and the three
# golang.org/x modules in the ambient module cache).
sh_test(
    name = "plain_go_import_test",
    srcs = ["plain_go_import_test.sh"],
    args = [
        "$(location //:gopath)",
        "$(location //:go.mod)",
        "$(location //:go.sum)",
    ],
    data = [
        "//:gopath",
        "//:go.mod",
        "//:go.sum",
    ],
    tags = [
        "manual",
    ],
)
