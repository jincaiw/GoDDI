// Minimal HTTP client for the isolated lab: busybox wget in the client image
// has no PUT, and the API update path needs one.
package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

func main() {
	method := flag.String("method", "GET", "HTTP method")
	url := flag.String("url", "", "URL")
	body := flag.String("body", "", "request body")
	token := flag.String("token", "", "bearer token")
	csrf := flag.String("csrf", "", "CSRF token")
	flag.Parse()
	if *url == "" {
		fmt.Fprintln(os.Stderr, "url is required")
		os.Exit(2)
	}
	var rdr io.Reader
	if *body != "" {
		rdr = strings.NewReader(*body)
	}
	req, err := http.NewRequest(*method, *url, rdr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	req.Header.Set("Content-Type", "application/json")
	if *token != "" {
		req.Header.Set("Authorization", "Bearer "+*token)
	}
	if *csrf != "" {
		req.Header.Set("X-CSRF-Token", *csrf)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	fmt.Printf("HTTP %d\n%s\n", resp.StatusCode, string(data))
	if resp.StatusCode >= 400 {
		os.Exit(1)
	}
}
