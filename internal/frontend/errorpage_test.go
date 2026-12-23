// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package frontend

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/pkgsite/internal"
	pagepkg "golang.org/x/pkgsite/internal/frontend/page"
	"golang.org/x/pkgsite/internal/frontend/serrors"
)

// TestServeErrorDoesNotModifyError checks that serving an error leaves it
// unchanged, so that handlers for concurrent requests can return the same error.
func TestServeErrorDoesNotModifyError(t *testing.T) {
	s, _ := newTestServer(t, nil)
	// Set these as in production. When both are set, serveErrorPage assumes
	// that the page's BasePage has already been filled in.
	s.appVersionLabel = "label"
	s.googleTagManagerID = "id"

	newError := func() *serrors.ServerError {
		return &serrors.ServerError{Status: http.StatusNotFound, Epage: &pagepkg.ErrorPage{}}
	}
	shared := newError()
	h := s.errorHandler(func(http.ResponseWriter, *http.Request, internal.DataSource) error {
		return shared
	})
	serve := func(method, query string) string {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, "/x?q="+query, nil))
		return w.Body.String()
	}

	// Each page must be rendered for its own request.
	for _, q := range []string{"first", "second"} {
		if body := serve(http.MethodGet, q); !strings.Contains(body, `value="`+q+`"`) {
			t.Errorf("page for query %q does not contain the query", q)
		}
	}
	serve(http.MethodPost, "")
	if want := newError(); !reflect.DeepEqual(shared, want) {
		t.Errorf("error was modified:\ngot  %+v\nwant %+v", shared, want)
	}
}
