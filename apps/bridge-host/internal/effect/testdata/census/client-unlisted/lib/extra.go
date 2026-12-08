package lib

import "net/http"

// Fetch makes a client the census doesn't list.
func Fetch() *http.Client { return &http.Client{} }
