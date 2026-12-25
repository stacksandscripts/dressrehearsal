package sandbox

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

// Get is a web request to a service of the copy.
type Get struct {
	URL      string
	Status   int
	Contains string
}

const largestPage = 10 << 20

func webClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		// A redirect usually leads to the public address, which can't be reached.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		// Nobody else is on this network, and certificates are often self-signed.
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
}

// do makes the request. Its errors never include the page, which could hold
// something private.
func (g Get) do() error {
	client := webClient(15 * time.Second)
	resp, err := client.Get(g.URL)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("no answer (%w)", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != g.Status {
		return fmt.Errorf("answered with status %d, not %d", resp.StatusCode, g.Status)
	}
	if g.Contains != "" {
		page, err := io.ReadAll(io.LimitReader(resp.Body, largestPage))
		if err != nil {
			return errors.New("stopped answering part-way")
		}
		if !bytes.Contains(page, []byte(g.Contains)) {
			return fmt.Errorf("the page doesn't contain %q", g.Contains)
		}
	}
	return nil
}

// Get makes a request from a container on one of the run's networks. unsure is
// set if the request itself couldn't be made.
func (r *Run) Get(ctx context.Context, network string, g Get) (problem, unsure error) {
	encoded, err := json.Marshal(g)
	if err != nil {
		return nil, err
	}
	out, stderr, err := r.d.Run(ctx, r.container(network, []string{"--rm"}, cmdGet, string(encoded))...)
	var res helperResult
	if json.Unmarshal(out, &res) != nil {
		return nil, docker.Error("couldn't run a web check", err, stderr)
	}
	if res.Error != "" {
		return errors.New(res.Error), nil
	}
	return nil, err
}
