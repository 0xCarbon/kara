# gVisor

This branch is a synthetic branch, containing Go sources and the C sources of
runsc's sidecars, that is compatible with standard Go tools. Build runsc and
its Go sidecars with CGO_ENABLED=0. For the C sidecars' compiler and linker
flags, see runsc/sidecar.bzl on the master commit merged into this go branch
commit. See the master branch for authoritative sources and tests.
