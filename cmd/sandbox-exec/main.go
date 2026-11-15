/*
Copyright 2026 Agent-IDP Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Command sandbox-exec is a SandboxService sandbox's daemon (pkg/sandboxexec).
//
//	sandbox-exec install <path>   copy this binary to path (the init container: no shell needed)
//	sandbox-exec serve            serve on :9000, the sandbox's main process
//
// serve reads SANDBOX_EXEC_TOKEN_FILE (the service's token), SANDBOX_EXEC_WORKDIR (default
// /workspace) and SANDBOX_EXEC_MAX_UPLOAD (bytes). With SANDBOX_EXEC_NATS_RELAY (the service's
// NATS, host:port) it also relays TrueForge Code Mode from localhost:4444.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/intutic/agent-idp/pkg/sandboxexec"
)

func install(target string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	in, err := os.Open(self)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func serve() error {
	// A Substrate actor has no Secret volumes, so its token comes as a literal variable, kept out
	// of the commands' environment.
	token := []byte(os.Getenv("SANDBOX_EXEC_TOKEN"))
	_ = os.Unsetenv("SANDBOX_EXEC_TOKEN")
	if tokenFile := os.Getenv("SANDBOX_EXEC_TOKEN_FILE"); len(token) == 0 {
		if tokenFile == "" {
			return errors.New("neither SANDBOX_EXEC_TOKEN nor SANDBOX_EXEC_TOKEN_FILE is set")
		}
		var err error
		if token, err = os.ReadFile(tokenFile); err != nil {
			return fmt.Errorf("reading the token: %w", err)
		}
	}
	// Substrate's router reaches an actor's port 80; a pod is reached on sandboxexec.Port.
	port := sandboxexec.Port
	if v := os.Getenv("SANDBOX_EXEC_PORT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil || p <= 0 || p > 65535 {
			return fmt.Errorf("SANDBOX_EXEC_PORT %q is not a port", v)
		}
		port = p
	}
	// "." is the container's own working directory, the image's WORKDIR (a Native sandbox, where
	// tasks expect it, as Docker runs them); /workspace stays the sandbox's writable home.
	home, workdir := "/workspace", os.Getenv("SANDBOX_EXEC_WORKDIR")
	switch workdir {
	case "":
		workdir = home
	case ".":
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		workdir = wd
	}
	maxUpload := int64(256 << 20)
	if v := os.Getenv("SANDBOX_EXEC_MAX_UPLOAD"); v != "" {
		var err error
		if maxUpload, err = strconv.ParseInt(v, 10, 64); err != nil || maxUpload <= 0 {
			return fmt.Errorf("SANDBOX_EXEC_MAX_UPLOAD %q is not a positive integer", v)
		}
	}
	d := &sandboxexec.Daemon{Token: strings.TrimSpace(string(token)), Workdir: workdir, Home: home, MaxUpload: maxUpload}
	if v := os.Getenv("SANDBOX_EXEC_RUN_AS"); v != "" && os.Getuid() == 0 {
		uid, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return fmt.Errorf("SANDBOX_EXEC_RUN_AS %q is not a user ID", v)
		}
		d.RunAs = &syscall.Credential{Uid: uint32(uid), Gid: uint32(uid)}
		// The user gets its home and its working directory, never the root of the filesystem.
		for _, dir := range []string{home, workdir} {
			if dir == "/" {
				continue
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			if err := os.Chown(dir, int(uid), int(uid)); err != nil {
				return fmt.Errorf("giving %s to user %d: %w", dir, uid, err)
			}
		}
	}
	srv := &http.Server{Addr: fmt.Sprintf(":%d", port), Handler: d.Handler(), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	if upstream := os.Getenv("SANDBOX_EXEC_NATS_RELAY"); upstream != "" {
		relay := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", sandboxexec.CodeModePort),
			Handler: (&sandboxexec.NATSRelay{Upstream: upstream}).Handler(), ReadHeaderTimeout: 10 * time.Second}
		go func() {
			<-ctx.Done()
			_ = relay.Close()
		}()
		go func() {
			if err := relay.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				log.Printf("sandbox-exec: Code Mode relay: %v", err)
			}
		}()
		log.Printf("sandbox-exec relaying Code Mode from %s to %s", relay.Addr, upstream)
	}
	log.Printf("sandbox-exec serving on %s, workdir %s", srv.Addr, workdir)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func main() {
	var err error
	switch {
	case len(os.Args) == 3 && os.Args[1] == "install":
		err = install(os.Args[2])
	case len(os.Args) == 2 && os.Args[1] == "serve":
		err = serve()
	default:
		err = errors.New("usage: sandbox-exec install <path> | sandbox-exec serve")
	}
	if err != nil {
		log.Fatal(err)
	}
}
