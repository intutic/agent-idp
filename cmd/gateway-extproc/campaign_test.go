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

package main

import (
	"context"
	"testing"
	"time"
)

// A lost lease ends run; campaign stands again until the context ends.
func TestCampaignStandsAgainAfterLosingTheLease(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	runs := 0
	done := make(chan struct{})
	go func() {
		campaign(ctx, time.Millisecond, func(context.Context) {
			if runs++; runs == 3 {
				cancel()
			}
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("campaign did not stop when its context ended")
	}
	if runs != 3 {
		t.Errorf("ran %d times, want 3: it must stand again after each loss, and stop once cancelled", runs)
	}
}
