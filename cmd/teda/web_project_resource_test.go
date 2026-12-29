package main

import (
	"io"
	"net/http"
	"testing"

	"teda/internal/uiprotocol"
)

func TestWebProjectResourceStreamingAndBinding(t *testing.T) {
	p := webProjectBinding{info: webProjectInfo{InstanceID: "instance", WorkspaceID: "workspace"}}
	response := func() *http.Response {
		h := http.Header{}
		for key, value := range map[string]string{"Content-Type": "application/octet-stream", "Content-Disposition": "attachment; filename=report.txt", "Content-Length": "8388608", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", "Content-Security-Policy": "default-src 'none'; frame-ancestors 'none'", uiprotocol.WebResourceInstanceHeader: "instance", uiprotocol.WebResourceWorkspaceHeader: "workspace"} {
			h.Set(key, value)
		}
		return &http.Response{Header: h, StatusCode: 200, Body: io.NopCloser(io.LimitReader(resourceZeroReader{}, 8<<20))}
	}
	h := &webProjectsHandler{}
	output := &resourceCountingWriter{header: http.Header{}}
	h.forwardProjectResource(output, p, response())
	if output.status != 200 || output.bytes != 8<<20 || output.maxWrite > 32<<10 || output.header.Get("Content-Length") != "8388608" {
		t.Fatalf("streamed status=%d bytes=%d chunk=%d", output.status, output.bytes, output.maxWrite)
	}
	for _, test := range []struct{ key, value string }{{uiprotocol.WebResourceInstanceHeader, "other"}, {uiprotocol.WebResourceWorkspaceHeader, "other"}, {"Content-Disposition", "inline"}, {"Content-Length", "-1"}, {"Content-Length", "268435457"}, {"Content-Length", ""}, {"Cache-Control", "public"}, {"X-Content-Type-Options", ""}} {
		resp := response()
		resp.Header.Set(test.key, test.value)
		writer := &resourceCountingWriter{header: http.Header{}}
		h.forwardProjectResource(writer, p, resp)
		if writer.status == 200 || writer.bytes > 4096 {
			t.Fatalf("invalid %s = %s accepted", test.key, test.value)
		}
	}
	resp := response()
	resp.Header.Add(uiprotocol.WebResourceInstanceHeader, "instance")
	output = &resourceCountingWriter{header: http.Header{}}
	h.forwardProjectResource(output, p, resp)
	if output.status == 200 {
		t.Fatal("duplicate identity accepted")
	}
}

type resourceZeroReader struct{}

func (resourceZeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

type resourceCountingWriter struct {
	header                  http.Header
	status, bytes, maxWrite int
}

func (w *resourceCountingWriter) Header() http.Header    { return w.header }
func (w *resourceCountingWriter) WriteHeader(status int) { w.status = status }
func (w *resourceCountingWriter) Write(p []byte) (int, error) {
	w.bytes += len(p)
	if len(p) > w.maxWrite {
		w.maxWrite = len(p)
	}
	return len(p), nil
}
