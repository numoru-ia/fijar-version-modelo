// Command mock-llm serves a fictitious OpenAI-compatible chat-completions API on
// localhost, for tests and demos. It never calls a real provider.
//
//	mock-llm -addr 127.0.0.1:8090 -alias deepseek-flash=demo-flash-a -regressed demo-flash-b
//
// Switch the model behind an alias at runtime:
//
//	curl -X POST localhost:8090/admin/alias -d '{"alias":"deepseek-flash","model":"demo-flash-b"}'
package main

import (
	"flag"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/numoru-ia/fijar-version-modelo/internal/mock"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8090", "listen address")
	aliases := flag.String("alias", "deepseek-flash=demo-flash-a", "alias=model pairs, comma separated (fictitious models)")
	regressed := flag.String("regressed", "", "comma-separated models that answer extraction prompts in prose (to give the gate a regression to catch)")
	flag.Parse()

	am, err := mock.ParseAliases(*aliases)
	if err != nil {
		log.Fatal(err)
	}
	var reg []string
	for _, m := range strings.Split(*regressed, ",") {
		if m = strings.TrimSpace(m); m != "" {
			reg = append(reg, m)
		}
	}
	for _, a := range mock.Sorted(am) {
		log.Printf("alias %s -> %s", a, am[a])
	}
	srv := &http.Server{Addr: *addr, Handler: mock.New(am, reg).Handler(), ReadHeaderTimeout: 5 * time.Second}
	log.Printf("mock-llm listening on http://%s/v1", *addr)
	log.Fatal(srv.ListenAndServe())
}
