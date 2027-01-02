//go:build js

/*
Copyright © 2026 Benny Powers <web@bennypowers.com>

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU General Public License for more details.

You should have received a copy of the GNU General Public License
along with this program. If not, see <http://www.gnu.org/licenses/>.
*/

package cdn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"syscall/js"
	"time"
)

// fetch reads the Fetch API's response stream so a body without a known
// length can be stopped before the browser buffers the entire response.
func (f *HTTPFetcher) fetch(ctx context.Context, url string, headers map[string]string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, newContextFetchError(url, err)
	}
	if url == "" {
		return nil, newFetchError(url, errors.New("endpoint cannot be empty"))
	}

	// Keep relative registry paths rooted at the origin, even on nested pages.
	requestURL := url
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		if location := js.Global().Get("location"); location.Truthy() {
			requestURL = location.Get("origin").String() + "/" + strings.TrimLeft(url, "/")
		}
	}

	controller := js.Global().Get("AbortController").New()
	abort := func() { controller.Call("abort") }
	stop := context.AfterFunc(ctx, abort)
	defer stop()

	// Only one promise is outstanding at a time. Reuse the callbacks across
	// the fetch and all reads, and release them once the last promise settles.
	type result struct {
		value js.Value
		err   error
	}
	done := make(chan result, 1)
	resolve := js.FuncOf(func(_ js.Value, args []js.Value) any {
		done <- result{value: args[0]}
		return nil
	})
	defer resolve.Release()
	reject := js.FuncOf(func(_ js.Value, args []js.Value) any {
		done <- result{err: errors.New(js.Global().Call("String", args[0]).String())}
		return nil
	})
	defer reject.Release()
	await := func(promise js.Value) (js.Value, error) {
		promise.Call("then", resolve, reject)
		r := <-done
		if err := ctx.Err(); err != nil {
			return js.Undefined(), newContextFetchError(url, err)
		}
		if r.err != nil {
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= 10*time.Millisecond {
				return js.Undefined(), newContextFetchError(url, context.DeadlineExceeded)
			}
			return js.Undefined(), newFetchError(url, r.err)
		}
		return r.value, nil
	}

	h := make(map[string]any, len(headers))
	for key, value := range headers {
		h[key] = value
	}
	resp, err := await(js.Global().Call("fetch", requestURL, map[string]any{
		"headers": h,
		"signal":  controller.Get("signal"),
	}))
	if err != nil {
		return nil, err
	}
	if status := resp.Get("status").Int(); status != 200 {
		abort()
		return nil, &FetchError{
			URL:        url,
			StatusCode: status,
			Message:    fmt.Sprintf("HTTP %d", status),
		}
	}

	maxSize := f.effectiveMaxResponseSize()
	body := []byte{}
	stream := resp.Get("body")
	if stream.IsNull() {
		return body, nil
	}
	reader := stream.Call("getReader")
	defer reader.Call("releaseLock")
	for {
		part, err := await(reader.Call("read"))
		if err != nil {
			return nil, err
		}
		if part.Get("done").Bool() {
			return body, nil
		}
		chunk := part.Get("value")
		n := chunk.Length()
		if n > maxSize-len(body) {
			abort()
			return nil, newTooLargeError(url, maxSize)
		}
		offset := len(body)
		body = append(body, make([]byte, n)...)
		js.CopyBytesToGo(body[offset:], chunk)
	}
}
