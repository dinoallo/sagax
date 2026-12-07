package agent

import (
	"reflect"
	"strings"
	"testing"
)

func TestRewriteKubeconfigServerYAML(t *testing.T) {
	in := `apiVersion: v1
kind: Config
clusters:
- name: a
  cluster:
    server: https://kubernetes.default.svc
    certificate-authority-data: abc
`
	out := rewriteKubeconfigServer(in, "https://192.0.2.10:6443")
	if strings.Contains(out, "kubernetes.default.svc") {
		t.Fatalf("internal server not replaced: %s", out)
	}
	if !strings.Contains(out, "server: https://192.0.2.10:6443") {
		t.Fatalf("external server missing: %s", out)
	}
}

func TestRewriteKubeconfigServerJSON(t *testing.T) {
	in := `{"apiVersion":"v1","kind":"Config","clusters":[{"name":"a","cluster":{"server":"https://kubernetes.default.svc","certificate-authority-data":"abc"}}]}`
	out := rewriteKubeconfigServer(in, "https://192.0.2.10:6443")
	if strings.Contains(out, "kubernetes.default.svc") {
		t.Fatalf("internal server not replaced: %s", out)
	}
	if !strings.Contains(out, "https://192.0.2.10:6443") {
		t.Fatalf("external server missing: %s", out)
	}
}

func TestParseLabels(t *testing.T) {
	got, err := ParseLabels("env=e2e,arch=amd64")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]string{"env": "e2e", "arch": "amd64"}) {
		t.Fatalf("unexpected labels: %+v", got)
	}
	got, err = ParseLabels(`{"env":"e2e","arch":"arm64"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]string{"env": "e2e", "arch": "arm64"}) {
		t.Fatalf("unexpected JSON labels: %+v", got)
	}
	if _, err := ParseLabels("bad"); err == nil {
		t.Fatal("expected error for invalid label")
	}
}

func TestParseCapabilities(t *testing.T) {
	got := ParseCapabilities("k8s-admin, node-ssh")
	if !reflect.DeepEqual(got, []string{"k8s-admin", "node-ssh"}) {
		t.Fatalf("unexpected capabilities: %+v", got)
	}
}
