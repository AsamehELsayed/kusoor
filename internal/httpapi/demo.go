package httpapi

import (
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Demo switches on the local try-it page and the read-only routes it needs.
// It is nil in normal running, and then none of them exist.
type Demo struct {
	Dir     string   // the built front end (web/dist)
	Tickers []string // the stocks the page lists, in this order
}

// CheckDemoAddr refuses a listen address that other machines could reach: the
// demo page asks for the admin token, so it must stay on this computer.
func CheckDemoAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err == nil {
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
			return nil
		}
	}
	return fmt.Errorf("httpapi: demo mode listens on this computer only; set HTTP_ADDR to 127.0.0.1:8080, not %q", addr)
}

const pagePolicy = "default-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

func checkDemo(d *Demo) error {
	if info, err := os.Stat(filepath.Join(d.Dir, "index.html")); err != nil || info.IsDir() {
		return fmt.Errorf("httpapi: no index.html in %q; build the page first (npm run build in web)", d.Dir)
	}
	return nil
}

func (s *Server) demoRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/demo/prices", s.user(s.demoPrices))
	mux.HandleFunc("GET /v1/admin/demo/batches", s.admin(s.demoBatches))
	mux.Handle("GET /", page(os.DirFS(s.cfg.Demo.Dir)))
}

// page serves the built files. Folders are never listed.
func page(files fs.FS) http.Handler {
	next := http.FileServerFS(files)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if name := strings.TrimPrefix(r.URL.Path, "/"); name != "" {
			info, err := fs.Stat(files, name)
			if err != nil || info.IsDir() {
				http.NotFound(w, r)
				return
			}
		}
		w.Header().Set("Content-Security-Policy", pagePolicy)
		next.ServeHTTP(w, r)
	})
}

type price struct {
	Ticker string `json:"ticker"`
	Price  int64  `json:"price_piastres"`
}

func (s *Server) demoPrices(w http.ResponseWriter, _ *http.Request, _ int64) {
	out := make([]price, 0, len(s.cfg.Demo.Tickers))
	for _, t := range s.cfg.Demo.Tickers {
		p, err := s.cfg.App.Prices(t)
		if err != nil {
			s.fail(w, err)
			return
		}
		out = append(out, price{Ticker: t, Price: p})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) demoBatches(w http.ResponseWriter, r *http.Request) {
	rows, err := s.cfg.App.RecentBatches(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}
