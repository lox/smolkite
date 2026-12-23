// Command smolkite-monitor reports a Buildkite queue's health to Gatus.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"
)

type monitor struct {
	queue, metricsURL, gatus     string
	metricsToken, heartbeatToken string
	backlog, lastSample          time.Time
}

func main() {
	m := monitor{metricsURL: "https://agent.buildkite.com/v3/metrics"}
	flag.StringVar(&m.queue, "queue", "", "Buildkite queue key (lowercase letters, digits and hyphens)")
	flag.StringVar(&m.gatus, "gatus", "", "Gatus HTTPS origin")
	metrics := flag.String("metrics-token-file", "", "Buildkite read_metrics token file")
	heartbeat := flag.String("heartbeat-token-file", "", "Gatus external endpoint token file")
	flag.Parse()
	u, err := url.Parse(m.gatus)
	if flag.NArg() != 0 || !regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`).MatchString(m.queue) ||
		err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RequestURI() != "/" || u.Fragment != "" ||
		*metrics == "" || *heartbeat == "" {
		flag.Usage()
		os.Exit(2)
	}
	m.gatus = "https://" + u.Host
	m.metricsToken = readToken(*metrics)
	m.heartbeatToken = readToken(*heartbeat)
	if m.metricsToken == m.heartbeatToken {
		log.Fatal("Buildkite and Gatus need separate tokens")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	now := time.Now()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := m.sample(ctx, now); err != nil && ctx.Err() == nil {
			log.Print(err)
		}
		select {
		case <-ctx.Done():
			return
		case now = <-ticker.C:
		}
	}
}

func readToken(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		log.Fatal(err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" || strings.ContainsAny(token, "\r\n") {
		log.Fatalf("invalid token file %s", path)
	}
	return token
}

var client = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (m *monitor) sample(ctx context.Context, now time.Time) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.metricsURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Token "+m.metricsToken)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("Buildkite metrics: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Buildkite metrics: HTTP %d", resp.StatusCode)
	}
	var metrics struct {
		Agents struct {
			Queues map[string]struct{ Total *uint }
		}
		Jobs struct {
			Queues map[string]struct{ Scheduled *uint }
		}
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&metrics) != nil || metrics.Agents.Queues == nil || metrics.Jobs.Queues == nil {
		return errors.New("Buildkite metrics: invalid queue data")
	}
	// A missing queue counts as zero. An entry without its counter is invalid.
	agents, hasAgents := metrics.Agents.Queues[m.queue]
	jobs, hasJobs := metrics.Jobs.Queues[m.queue]
	if (hasAgents && agents.Total == nil) || (hasJobs && jobs.Scheduled == nil) {
		return errors.New("Buildkite metrics: missing queue counter")
	}
	if !hasJobs || *jobs.Scheduled == 0 {
		m.backlog = time.Time{}
	} else if m.backlog.IsZero() || now.Sub(m.lastSample) > 90*time.Second {
		m.backlog = now
	}
	m.lastSample = now
	return errors.Join(
		m.push(ctx, "agents", hasAgents && *agents.Total > 0),
		m.push(ctx, "queue", m.backlog.IsZero() || now.Sub(m.backlog) < 5*time.Minute),
	)
}

func (m *monitor) push(ctx context.Context, check string, up bool) error {
	target := fmt.Sprintf("%s/api/v1/endpoints/smolkite_%s-%s/external?success=%t", m.gatus, m.queue, check, up)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+m.heartbeatToken)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("Gatus %s: %w", check, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Gatus %s: HTTP %d", check, resp.StatusCode)
	}
	return nil
}
