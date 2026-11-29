package l4

// The generated files are committed so the module builds without clang;
// regenerate inside the toolchain image with ./l4/generate.sh.
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -cflags "-O2 -g -Wall" -target bpfel -type flow_key -type backend -type lb_config -type counter xdp bpf/xdp.c
