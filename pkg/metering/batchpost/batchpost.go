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

// Package batchpost posts records to usage-ingest without ever blocking the request path that
// produces them: Record queues and returns; one background goroutine posts small batches. A
// full queue or a failed post drops records with a log line — what goes through it (decision
// logs, gateway call spans) is an account of traffic, never a control on it. Free of
// pkg/metering's Postgres driver, so the guardian sidecar can use it.
package batchpost

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"sync"
	"time"
)

const (
	queueSize     = 1024
	batchSize     = 64
	flushInterval = time.Second
	postTimeout   = 5 * time.Second
)

// Encoder turns one batch into a request body and its content type.
type Encoder[T any] func(batch []T) (body []byte, contentType string, err error)

// Sink queues T records and posts them to url, encoded by encode.
type Sink[T any] struct {
	name   string
	url    string
	encode Encoder[T]
	client *http.Client
	queue  chan T
	wg     sync.WaitGroup
	once   sync.Once
	done   chan struct{}
}

// New starts a Sink posting to url. name labels its log lines.
func New[T any](name, url string, encode Encoder[T]) *Sink[T] {
	s := &Sink[T]{name: name, url: url, encode: encode, client: &http.Client{Timeout: postTimeout},
		queue: make(chan T, queueSize), done: make(chan struct{})}
	s.wg.Add(1)
	go s.run()
	return s
}

// Record queues v, and reports false (dropping it) when the queue is full. Never blocks.
func (s *Sink[T]) Record(v T) bool {
	select {
	case s.queue <- v:
		return true
	default:
		return false
	}
}

// Close flushes what is queued and stops the poster.
func (s *Sink[T]) Close() {
	s.once.Do(func() { close(s.done) })
	s.wg.Wait()
}

func (s *Sink[T]) run() {
	defer s.wg.Done()
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	var batch []T
	flush := func() {
		if len(batch) == 0 {
			return
		}
		s.post(batch)
		batch = nil
	}
	for {
		select {
		case v := <-s.queue:
			batch = append(batch, v)
			if len(batch) >= batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-s.done:
			for {
				select {
				case v := <-s.queue:
					batch = append(batch, v)
				default:
					flush()
					return
				}
			}
		}
	}
}

func (s *Sink[T]) post(batch []T) {
	body, contentType, err := s.encode(batch)
	if err != nil {
		log.Printf("%s: encoding %d record(s): %v", s.name, len(batch), err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), postTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		log.Printf("%s: building request: %v", s.name, err)
		return
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := s.client.Do(req)
	if err != nil {
		log.Printf("%s: posting %d record(s) to %s: %v", s.name, len(batch), s.url, err)
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		log.Printf("%s: %s answered %d for %d record(s)", s.name, s.url, resp.StatusCode, len(batch))
	}
}
