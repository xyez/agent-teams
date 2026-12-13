package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"time"
)

// Serve and ServeDynamic share one output owner. Only dynamic pane discovery
// retains the existing binding ticker; tool discovery itself is event driven.
func Serve(ctx context.Context, input io.Reader, output io.Writer, config Config) error {
	return serve(ctx, input, output, config, nil)
}

func ServeDynamic(ctx context.Context, input io.Reader, output io.Writer, resolve func(context.Context) (Config, error)) error {
	return serve(ctx, input, output, Config{}, resolve)
}

func serve(ctx context.Context, input io.Reader, output io.Writer, config Config, resolve func(context.Context) (Config, error)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lines := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(input)
		scanner.Buffer(make([]byte, 4096), 1<<20)
		for scanner.Scan() {
			select {
			case lines <- append([]byte(nil), scanner.Bytes()...):
			case <-ctx.Done():
				return
			}
		}
		readErr <- scanner.Err()
	}()
	encoder := json.NewEncoder(output)
	s, closeServer := newServer(config)
	var stopWatch context.CancelFunc
	var watchDone chan struct{}
	var updates chan Config
	stopWatcher := func() {
		if stopWatch != nil {
			stopWatch()
			<-watchDone
			stopWatch = nil
		}
	}
	startWatcher := func() {
		updates = make(chan Config, 1)
		if s.config.Socket == "" {
			return
		}
		watchCtx, stop := context.WithCancel(ctx)
		stopWatch = stop
		watchDone = make(chan struct{})
		current, client, signals, done := s.config, s.stream, updates, watchDone
		go func() { defer close(done); watchCatalog(watchCtx, client, current, signals) }()
	}
	startWatcher()
	defer func() { stopWatcher(); closeServer() }()
	initialized := false
	notify := func() error {
		return encoder.Encode(map[string]string{"jsonrpc": "2.0", "method": "notifications/tools/list_changed"})
	}
	refreshBinding := func() error {
		if resolve == nil {
			return nil
		}
		config, err := resolve(ctx)
		if err != nil {
			return err
		}
		if config == s.config {
			return nil
		}
		boundary := (config.Socket == "") != (s.config.Socket == "")
		oldVersion, oldKnown := s.version, s.known
		stopWatcher()
		closeServer()
		s, closeServer = newServer(config)
		if !boundary {
			s.version, s.known = oldVersion, oldKnown
		}
		startWatcher()
		if initialized && boundary {
			return notify()
		}
		return nil
	}
	var tick <-chan time.Time
	if resolve != nil {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		tick = ticker.C
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick:
			if initialized {
				if err := refreshBinding(); err != nil {
					return err
				}
			}
		case binding := <-updates:
			if binding != s.config || s.config.Socket == "" {
				continue
			}
			value, err := s.catalog(ctx)
			if err != nil {
				continue
			}
			changed := s.known && s.version != value.Version
			s.version, s.known = value.Version, true
			if initialized && changed {
				if err := notify(); err != nil {
					return err
				}
			}
		case raw, ok := <-lines:
			if !ok {
				if err := ctx.Err(); err != nil {
					return err
				}
				return <-readErr
			}
			var request request
			if json.Unmarshal(raw, &request) == nil {
				if request.Method == "notifications/initialized" {
					initialized = true
				}
				if request.Method == "tools/list" || request.Method == "tools/call" {
					if err := refreshBinding(); err != nil {
						return err
					}
				}
			}
			if result, send := s.handle(ctx, raw); send {
				if err := encoder.Encode(result); err != nil {
					return err
				}
			}
		}
	}
}
