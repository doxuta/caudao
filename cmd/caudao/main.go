// Command caudao runs the spending circuit breaker.
//
//	caudao init                      # write an example caudao.json
//	caudao serve -config caudao.json -listen :8484
//	caudao mock -listen :9787        # fake upstream for testing
//	caudao demo                      # watch the breaker trip, no API key needed
//	caudao status -url http://localhost:8484
//
// Point your agent at it:
//
//	ANTHROPIC_BASE_URL=http://localhost:8484
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/doxuta/caudao"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "init":
		if _, err := os.Stat("caudao.json"); err == nil {
			die(fmt.Errorf("caudao.json already exists"))
		}
		die(os.WriteFile("caudao.json", []byte(caudao.ExampleConfig), 0o644))
		fmt.Println("wrote caudao.json — edit budgets and prices, then: caudao serve")
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ExitOnError)
		cfgPath := fs.String("config", "caudao.json", "config file")
		listen := fs.String("listen", ":8484", "listen address")
		fs.Parse(os.Args[2:])
		cfg, err := caudao.LoadConfig(*cfgPath)
		die(err)
		ledger, err := caudao.OpenLedger(cfg.LedgerPath)
		die(err)
		p, err := caudao.NewProxy(cfg, ledger)
		die(err)
		// Listen before announcing, so a busy port never prints the address
		// to use.
		ln, err := net.Listen("tcp", *listen)
		die(err)
		fmt.Printf("caudao: metering %s on %s (daily cap $%.2f, ledger %s)\n", cfg.Upstream, *listen, cfg.DailyTotalUSD, cfg.LedgerPath)
		addr := *listen
		if strings.HasPrefix(addr, ":") {
			addr = "localhost" + addr
		}
		fmt.Printf("caudao: point your agent at it: ANTHROPIC_BASE_URL=http://%s\n", addr)
		die(http.Serve(ln, p))
	case "mock":
		fs := flag.NewFlagSet("mock", flag.ExitOnError)
		listen := fs.String("listen", ":9787", "listen address")
		fs.Parse(os.Args[2:])
		fmt.Printf("caudao mock upstream on %s\n", *listen)
		die(http.ListenAndServe(*listen, caudao.DefaultMock()))
	case "status":
		fs := flag.NewFlagSet("status", flag.ExitOnError)
		url := fs.String("url", "http://localhost:8484", "caudao base URL")
		fs.Parse(os.Args[2:])
		resp, err := http.Get(*url + "/caudao/status")
		die(err)
		defer resp.Body.Close()
		// caudao's own status always answers 200; anything else means the URL
		// is not caudao, which must not read as a healthy breaker.
		if resp.StatusCode != http.StatusOK {
			die(fmt.Errorf("%s/caudao/status answered %s: is caudao running at this URL?", *url, resp.Status))
		}
		io.Copy(os.Stdout, resp.Body)
	case "demo":
		demo()
	default:
		usage()
	}
}

// demo wires a mock upstream and a $0.05 proxy together in-process, fires one
// streaming request, and prints what an out-of-control agent would see.
func demo() {
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	die(err)
	mock := &caudao.MockUpstream{InputTokens: 3000, Deltas: 500, TokensPerDelta: 4, Delay: 25 * time.Millisecond}
	go http.Serve(upLn, mock)

	cfg := &caudao.Config{
		Upstream:      "http://" + upLn.Addr().String(),
		DailyTotalUSD: 0.05,
		Prices:        caudao.PriceTable{"mock-model": {InputPerMTok: 1, OutputPerMTok: 500}},
	}
	die(cfg.Validate())
	ledger, err := caudao.OpenLedger("") // in-memory for the demo
	die(err)
	p, err := caudao.NewProxy(cfg, ledger)
	die(err)
	pxLn, err := net.Listen("tcp", "127.0.0.1:0")
	die(err)
	go http.Serve(pxLn, p)
	base := "http://" + pxLn.Addr().String()

	fmt.Println("⚡ caudao demo — daily budget: $0.05, mock model at $500/MTok output")
	fmt.Println("→ an 'agent' starts an expensive streaming request through the breaker...")
	fmt.Println()

	resp, err := http.Post(base+"/v1/messages", "application/json",
		strings.NewReader(`{"model":"mock-model","stream":true,"max_tokens":100000,"messages":[{"role":"user","content":"go wild"}]}`))
	die(err)
	defer resp.Body.Close()

	deltas := 0
	sc := bufio.NewScanner(resp.Body)
	start := time.Now()
	for sc.Scan() {
		line := sc.Text()
		switch {
		case isDeltaEvent(line):
			deltas++
			if deltas%5 == 0 {
				total := spend(ledger)
				fmt.Printf("  streaming... %3d deltas, spent $%.4f\n", deltas, total)
			}
		case strings.Contains(line, "caudao_budget_exhausted"):
			fmt.Println()
			fmt.Println("💥 " + strings.TrimPrefix(line, "data: "))
		}
	}
	total := spend(ledger)
	fmt.Println()
	fmt.Printf("⏱  stream cut after %d deltas in %s — final spend $%.4f (cap $0.05)\n", deltas, time.Since(start).Round(time.Millisecond), total)
	fmt.Println("→ follow-up request while the breaker is open:")
	resp2, err := http.Post(base+"/v1/messages", "application/json",
		strings.NewReader(`{"model":"mock-model","messages":[]}`))
	die(err)
	body, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	fmt.Printf("  HTTP %d %s\n", resp2.StatusCode, strings.TrimSpace(string(body)))
}

// isDeltaEvent reports whether a stream line is one content_block_delta event.
// Each event arrives as two lines — "event: content_block_delta" and its "data:"
// line — and both carry the name, so matching it anywhere in the line counted
// every event twice. Counting the data lines counts events.
func isDeltaEvent(line string) bool {
	return strings.HasPrefix(line, "data:") && strings.Contains(line, "content_block_delta")
}

// spend includes what the running stream holds against the budget.
func spend(l *caudao.Ledger) float64 {
	_, total := l.Spent("mock-model")
	return total
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: caudao init|serve|mock|demo|status")
	os.Exit(2)
}

func die(err error) {
	if err != nil {
		// The library's errors already start with "caudao: "; add it only
		// to the ones that do not (os, net, encoding/json).
		msg := err.Error()
		if !strings.HasPrefix(msg, "caudao: ") {
			msg = "caudao: " + msg
		}
		fmt.Fprintln(os.Stderr, msg)
		os.Exit(1)
	}
}
