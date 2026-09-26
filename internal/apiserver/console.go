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

package apiserver

import (
	"io/fs"
	"net/http"
	"strings"
)

// consoleHandler serves the embedded console: static files by path, index.html for every
// other path so the app's own routing works on a reload.
func (s *Server) consoleHandler() http.Handler {
	if s.Console == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusNotFound, "the console was not built into this binary (make console)")
		})
	}
	files := http.FileServer(http.FS(s.Console))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		w.Header().Set("Cache-Control", "no-cache")
		// index.html is written directly: http.FileServer answers a request for it with a
		// redirect to "./", which loops behind a StripPrefix.
		if path == "" || path == "index.html" {
			s.serveIndex(w)
			return
		}
		if _, err := fs.Stat(s.Console, path); err != nil {
			s.serveIndex(w)
			return
		}
		files.ServeHTTP(w, r)
	})
}

func (s *Server) serveIndex(w http.ResponseWriter) {
	index, err := fs.ReadFile(s.Console, "index.html")
	if err != nil {
		writeError(w, http.StatusNotFound, "the console has no index.html")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(index)
}
