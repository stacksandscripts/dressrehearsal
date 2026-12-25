package sandbox

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/stacksandscripts/dressrehearsal/internal/docker"
)

const mostRedirects = 5

// pageStatus asks for a page and returns the status it ends up at, or 0 if
// there is no web answer. It follows redirects by their path only, so it never
// leaves the service it was sent to.
func pageStatus(address string) int {
	client := webClient(10 * time.Second)
	at, err := url.Parse(address)
	if err != nil {
		return 0
	}
	for range mostRedirects {
		resp, err := client.Get(at.String())
		if err != nil {
			return 0
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, largestPage))
		resp.Body.Close()
		next, err := resp.Location()
		if err != nil || resp.StatusCode < 300 || resp.StatusCode > 399 {
			return resp.StatusCode
		}
		next.Scheme, next.Host, next.User, next.Fragment = at.Scheme, at.Host, nil, ""
		if next.String() == at.String() {
			return resp.StatusCode // to another address, or to https
		}
		at = next
	}
	return http.StatusFound
}

// Pages asks for web pages from a container on one of the run's networks. It
// returns the status of each, without those that gave no web answer.
func (r *Run) Pages(ctx context.Context, network string, addresses []string) (map[string]int, error) {
	encoded, err := json.Marshal(addresses)
	if err != nil {
		return nil, err
	}
	out, stderr, err := r.d.Run(ctx, r.container(network, []string{"--rm"}, cmdPages, string(encoded))...)
	var res helperResult
	if json.Unmarshal(out, &res) != nil || err != nil || res.Error != "" {
		return nil, docker.Error("couldn't look at the start pages", err, stderr)
	}
	return res.Pages, nil
}

func pageStatuses(addresses []string) map[string]int {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		all   = map[string]int{}
		limit = make(chan struct{}, 20)
	)
	for _, a := range addresses {
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			if status := pageStatus(a); status != 0 {
				mu.Lock()
				defer mu.Unlock()
				all[a] = status
			}
		})
	}
	wg.Wait()
	return all
}
