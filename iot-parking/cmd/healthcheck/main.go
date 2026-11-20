// healthcheck is a standalone probe for images without a shell or wget.
package main

import (
	"fmt"
	"net/http"
	"os"
	"time"
)

func check(client *http.Client, url string) error {
	response, err := client.Get(url)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("unexpected HTTP status: %d", response.StatusCode)
	}
	return nil
}

func main() {
	client := &http.Client{Timeout: 3 * time.Second}
	if err := check(client, "http://127.0.0.1:8080/api/spots"); err != nil {
		fmt.Fprintln(os.Stderr, "API healthcheck failed")
		os.Exit(1)
	}
}
