package service

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
)

type workerSpec struct {
	ID       string `json:"id"`
	URL      string `json:"url"`
	TokenEnv string `json:"token_env"`
}
type project struct {
	ID       string   `json:"id"`
	KeyEnv   string   `json:"key_env"`
	Accounts []string `json:"accounts"`
}
type config struct {
	Workers     []workerSpec `json:"workers"`
	Projects    []project    `json:"projects"`
	PerAccount  int          `json:"max_active_per_account"`
	Global      int          `json:"max_active_total"`
	PollSeconds int          `json:"poll_seconds"`
}

var identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

func decodeJSON(r io.Reader, dest any) error {
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("expected a single JSON value")
	}
	return nil
}

func loadConfig(path string) (config, map[string]remote, map[[32]byte]project, error) {
	c := config{PerAccount: 1, Global: 2, PollSeconds: 8}
	workers := map[string]remote{}
	projects := map[[32]byte]project{}
	f, err := os.Open(path)
	if err != nil {
		return c, nil, nil, err
	}
	defer f.Close()
	if err = decodeJSON(f, &c); err != nil {
		return c, nil, nil, err
	}
	if c.PerAccount < 1 || c.Global < 1 || c.PollSeconds < 1 || c.PollSeconds > 3600 || len(c.Projects) == 0 {
		return c, nil, nil, errors.New("configure projects, positive concurrency limits and poll_seconds (1–3600)")
	}
	used := map[[32]byte]bool{}
	getKey := func(env string) (string, error) {
		v := os.Getenv(env)
		hash := sha256.Sum256([]byte(v))
		if len(v) < 24 || strings.ContainsAny(v, " \t\r\n") || used[hash] {
			return "", fmt.Errorf("set %s to a distinct secret of at least 24 characters without whitespace", env)
		}
		used[hash] = true
		return v, nil
	}
	urls := map[string]bool{}
	for _, s := range c.Workers {
		u, err := url.Parse(s.URL)
		if !identifier.MatchString(s.ID) || err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "/" && u.Path != "") {
			return c, nil, nil, fmt.Errorf("invalid worker %q", s.ID)
		}
		address := u.Scheme + "://" + u.Host
		if _, dup := workers[s.ID]; dup || urls[address] {
			return c, nil, nil, errors.New("duplicate worker ID or address")
		}
		token, err := getKey(s.TokenEnv)
		if err != nil {
			return c, nil, nil, err
		}
		urls[address] = true
		workers[s.ID] = remote{address: address, token: token, account: s.ID, client: workerClient()}
	}
	ids := map[string]bool{}
	for _, p := range c.Projects {
		if !identifier.MatchString(p.ID) || ids[p.ID] {
			return c, nil, nil, fmt.Errorf("invalid or duplicate project %q", p.ID)
		}
		if p.ID != "pool" && len(p.Accounts) == 0 {
			return c, nil, nil, fmt.Errorf("configure account bindings for project %q", p.ID)
		}
		for i, id := range p.Accounts {
			if _, ok := workers[id]; !ok || slices.Contains(p.Accounts[:i], id) {
				return c, nil, nil, fmt.Errorf("invalid account binding in project %q", p.ID)
			}
		}
		v, err := getKey(p.KeyEnv)
		if err != nil {
			return c, nil, nil, err
		}
		projects[sha256.Sum256([]byte(v))] = p
		ids[p.ID] = true
	}
	return c, workers, projects, nil
}
