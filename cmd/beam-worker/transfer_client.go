//go:build !devfault

package main

import "net/http"

func transferHTTPClient() *http.Client { return nil }
