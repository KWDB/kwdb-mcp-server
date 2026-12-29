package server

import (
	"os"
	"strings"
	"testing"
)

func TestDocsDocumentBuiltInAuth(t *testing.T) {
	docs := []struct {
		path string
		want []string
	}{
		{
			path: "../../README.md",
			want: []string{
				"--auth-token-file",
				"--target-authorization",
				"--allowed-db-hosts",
				"--rate-limit-rps",
				"--rate-limit-burst",
				"RemoteAddr",
				"X-Forwarded-For",
				"4290",
			},
		},
		{
			path: "../../README_zh.md",
			want: []string{
				"--auth-token-file",
				"--target-authorization",
				"--allowed-db-hosts",
				"--rate-limit-rps",
				"--rate-limit-burst",
				"RemoteAddr",
				"X-Forwarded-For",
				"4290",
			},
		},
	}
	for _, doc := range docs {
		body, err := os.ReadFile(doc.path)
		if err != nil {
			t.Fatalf("read %s: %v", doc.path, err)
		}
		text := string(body)
		for _, want := range doc.want {
			if !strings.Contains(text, want) {
				t.Errorf("%s is missing documented security text %q", doc.path, want)
			}
		}
	}
}
