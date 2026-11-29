// Command edgeload drives requests at the edge and prints what clients saw;
// it also appends one JSON line per run to --out.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/0xharryriddle/claude-platform/edge/load"
)

func main() {
	var o load.Options
	flag.StringVar(&o.URL, "url", "https://10.100.0.1", "base URL")
	flag.StringVar(&o.CAFile, "ca", "/certs/ca.pem", "CA certificate file")
	flag.IntVar(&o.Concurrency, "concurrency", 10, "workers, each with its own connection")
	flag.IntVar(&o.Requests, "requests", 100, "total requests (0: run for --duration)")
	flag.DurationVar(&o.Duration, "duration", 0, "run length when --requests is 0")
	flag.BoolVar(&o.Stream, "stream", true, "stream responses")
	flag.IntVar(&o.MaxTokens, "max-tokens", 20, "tokens per response")
	flag.IntVar(&o.BodyBytes, "body-bytes", 0, "pad the request body to this size")
	label := flag.String("label", "edgeload", "label in the JSON line")
	out := flag.String("out", "", "append the JSON line to this file")
	flag.Parse()

	start := time.Now()
	r := load.Run(context.Background(), o)
	fmt.Printf("%s: ok=%d http_errors=%d broken=%d conn_errors=%d in %s\n",
		*label, r.OK, r.HTTPErrors, r.Broken, r.ConnErrors, time.Since(start).Round(time.Millisecond))
	fmt.Printf("  ttfb p50=%s p99=%s  total p50=%s p99=%s max=%s mean=%s\n", r.TTFB.P50, r.TTFB.P99, r.Total.P50, r.Total.P99, r.Total.Max, r.Total.Mean)
	fmt.Printf("  backends %v  l7s %v  broken by l7 %v\n", r.Backends, r.L7s, r.BrokenL7s)
	line := r.JSON(*label)
	fmt.Println(string(line))
	if *out != "" {
		f, err := os.OpenFile(*out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer f.Close()
		f.Write(append(line, '\n'))
	}
}
