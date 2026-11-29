// SPDX-License-Identifier: GPL-2.0
// L4 load balancer data plane (Edge Layer, spec §5.1). For TCP packets to the
// VIP: find the flow's L7 in an LRU table, else in the Maglev table; push an
// outer IPv4 header (IP-in-IP) and send the frame back out (XDP_TX) to that L7.
#include <linux/bpf.h>
#include <linux/if_ether.h>
#include <linux/in.h>
#include <linux/ip.h>
#include <linux/tcp.h>
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_endian.h>

#define TABLE_SIZE 65537
#define MAX_BACKENDS 64
#define NO_BACKEND 0xFFFFFFFF
// stats indices after the per-backend counters
#define STAT_HITS (MAX_BACKENDS + 0)
#define STAT_MISSES (MAX_BACKENDS + 1)
#define STAT_PASSES (MAX_BACKENDS + 2)
#define STAT_DROPS (MAX_BACKENDS + 3)

struct flow_key {
	__be32 saddr, daddr;
	__be16 sport, dport;
	__u8 proto;
	__u8 pad[3];
};

struct backend {
	__be32 ip;
	__u8 mac[ETH_ALEN];
	__u8 pad[2];
};

struct lb_config {
	__be32 vip;
	__be16 port;
	__u8 own_mac[ETH_ALEN];
	__be32 own_ip;
	__u32 lru;
};

struct counter {
	__u64 packets, bytes;
};

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 65536);
	__type(key, struct flow_key);
	__type(value, __u32);
} flows SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, TABLE_SIZE);
	__type(key, __u32);
	__type(value, __u32);
} maglev SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, MAX_BACKENDS);
	__type(key, __u32);
	__type(value, struct backend);
} backends SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct lb_config);
} config SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, MAX_BACKENDS + 4);
	__type(key, __u32);
	__type(value, struct counter);
} stats SEC(".maps");

static __always_inline void count(__u32 idx, __u64 bytes)
{
	struct counter *c = bpf_map_lookup_elem(&stats, &idx);
	if (c) {
		c->packets++;
		c->bytes += bytes;
	}
}

static __always_inline __u32 rol32(__u32 w, __u32 s) { return (w << s) | (w >> (32 - s)); }

// Bob Jenkins' final mix, as in the kernel's jhash_3words.
static __always_inline __u32 jhash_3words(__u32 a, __u32 b, __u32 c, __u32 initval)
{
	a += 0xdeadbeef + initval;
	b += 0xdeadbeef + initval;
	c += 0xdeadbeef + initval;
	c ^= b; c -= rol32(b, 14);
	a ^= c; a -= rol32(c, 11);
	b ^= a; b -= rol32(a, 25);
	c ^= b; c -= rol32(b, 16);
	a ^= c; a -= rol32(c, 4);
	b ^= a; b -= rol32(a, 14);
	c ^= b; c -= rol32(b, 24);
	return c;
}

static __always_inline __u16 ipv4_csum(struct iphdr *ip)
{
	__u16 *p = (__u16 *)ip;
	__u32 s = 0;
#pragma unroll
	for (int i = 0; i < 10; i++)
		s += p[i];
	s = (s & 0xffff) + (s >> 16);
	s = (s & 0xffff) + (s >> 16);
	return ~s;
}

SEC("xdp")
int balance(struct xdp_md *ctx)
{
	void *data = (void *)(long)ctx->data, *end = (void *)(long)ctx->data_end;
	__u64 len = end - data;
	__u32 zero = 0;

	struct ethhdr *eth = data;
	struct iphdr *ip = (void *)(eth + 1);
	if ((void *)(ip + 1) > end || eth->h_proto != bpf_htons(ETH_P_IP))
		goto pass;
	if (ip->ihl != 5 || ip->protocol != IPPROTO_TCP || (ip->frag_off & bpf_htons(0x3fff)))
		goto pass; // options, non-TCP or a fragment (MF set or offset)
	struct tcphdr *tcp = (void *)(ip + 1);
	if ((void *)(tcp + 1) > end)
		goto pass;
	struct lb_config *cfg = bpf_map_lookup_elem(&config, &zero);
	if (!cfg || ip->daddr != cfg->vip || tcp->dest != cfg->port)
		goto pass;

	struct flow_key key = {
		.saddr = ip->saddr, .daddr = ip->daddr,
		.sport = tcp->source, .dport = tcp->dest, .proto = ip->protocol,
	};
	__u32 b = NO_BACKEND, *hit = cfg->lru ? bpf_map_lookup_elem(&flows, &key) : 0;
	if (hit) {
		b = *hit;
		count(STAT_HITS, 0);
	} else {
		__u32 slot = jhash_3words(key.saddr, key.daddr,
					  ((__u32)key.sport << 16) | key.dport, key.proto) % TABLE_SIZE;
		__u32 *t = bpf_map_lookup_elem(&maglev, &slot);
		if (t)
			b = *t;
		count(STAT_MISSES, 0);
		if (b != NO_BACKEND && cfg->lru)
			bpf_map_update_elem(&flows, &key, &b, BPF_ANY);
	}
	if (b >= MAX_BACKENDS)
		goto drop;
	struct backend *be = bpf_map_lookup_elem(&backends, &b);
	if (!be || !be->ip)
		goto drop;
	count(b, len);

	__u8 tos = ip->tos;
	__be16 inner_len = ip->tot_len, df = ip->frag_off & bpf_htons(0x4000);
	if (bpf_xdp_adjust_head(ctx, -(int)sizeof(struct iphdr)))
		goto drop;
	data = (void *)(long)ctx->data;
	end = (void *)(long)ctx->data_end;
	eth = data;
	struct iphdr *outer = (void *)(eth + 1);
	if ((void *)(outer + 1) > end)
		goto drop;
	__builtin_memcpy(eth->h_dest, be->mac, ETH_ALEN);
	__builtin_memcpy(eth->h_source, cfg->own_mac, ETH_ALEN);
	eth->h_proto = bpf_htons(ETH_P_IP);
	outer->version = 4;
	outer->ihl = 5;
	outer->tos = tos;
	outer->tot_len = bpf_htons(bpf_ntohs(inner_len) + sizeof(struct iphdr));
	outer->id = 0;
	outer->frag_off = df;
	outer->ttl = 64;
	outer->protocol = IPPROTO_IPIP;
	outer->saddr = cfg->own_ip;
	outer->daddr = be->ip;
	outer->check = 0;
	outer->check = ipv4_csum(outer);
	return XDP_TX;

pass:
	count(STAT_PASSES, 0);
	return XDP_PASS;
drop:
	count(STAT_DROPS, 0);
	return XDP_DROP;
}

char LICENSE[] SEC("license") = "GPL";
