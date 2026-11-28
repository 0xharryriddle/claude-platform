package otelx

import (
	"context"
	"testing"
)

func TestSetupWithoutEndpointIsNoop(t *testing.T) {
	shutdown, err := Setup(context.Background(), "test", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if SpanType != "span.type" || Agent != "AGENT" || HTTP != "HTTP" {
		t.Fatal("span type constants changed")
	}
}
