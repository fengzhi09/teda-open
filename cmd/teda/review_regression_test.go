package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

type closedReviewWriter struct{}

func (closedReviewWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }
func TestReviewDisplayFailureStopsSubmit(t *testing.T) {
	f, client := newFakeBackend(t)
	err := diagnose(context.Background(), client, modelReady(), diagnoseRequest{SourceRef: "s-1", UseModel: true, AsJSON: true}, &bytes.Buffer{}, closedReviewWriter{})
	for _, call := range f.recorded() {
		if strings.Contains(call, "submit") {
			t.Fatalf("submitted after failed evidence display; error=%v calls=%v", err, f.recorded())
		}
	}
}
func TestReviewFlagErrorDoesNotEchoPath(t *testing.T) {
	marker := "/private/synthetic-secret-path"
	err := run([]string{"diagnose", "--turn", marker})
	if err != nil && strings.Contains(err.Error(), marker) {
		t.Fatalf("error echoed marker: %v", err)
	}
}

type refFailReviewWriter struct{ writes int }

func (w *refFailReviewWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 1 {
		return len(p), nil
	}
	return 0, errors.New("/private/synthetic-write-error")
}
func TestReviewRefDisplayFailureStopsSubmitAndReleases(t *testing.T) {
	f, client := newFakeBackend(t)
	err := diagnose(context.Background(), client, modelReady(), diagnoseRequest{SourceRef: "s-1", UseModel: true}, &bytes.Buffer{}, &refFailReviewWriter{})
	if err == nil {
		t.Fatal("expected display failure")
	}
	if strings.Contains(err.Error(), "synthetic-write-error") {
		t.Fatal("writer error leaked")
	}
	released := false
	for _, call := range f.recorded() {
		if strings.Contains(call, "submit") {
			t.Fatal("submitted after incomplete ref display")
		}
		if strings.Contains(call, "release") {
			released = true
		}
	}
	if !released {
		t.Fatal("snapshot was not released")
	}
}
func TestReviewAllArgumentErrorsAvoidSensitiveEcho(t *testing.T) {
	marker := "/private/synthetic-secret-path"
	for _, args := range [][]string{{marker}, {"diagnose", "--session", marker, marker}, {"inspect", "--unknown=" + marker}, {"diagnose", "--turn", marker}} {
		err := run(args)
		if err == nil {
			t.Fatalf("expected bad args error: %v", args)
		}
		if strings.Contains(err.Error(), marker) {
			t.Fatalf("sensitive echo: %v", err)
		}
	}
}
