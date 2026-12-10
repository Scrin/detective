package config_test

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/Scrin/detective/internal/config"
)

const kubeDir = "../../deploy/kubernetes"

// kubeDocs reads every YAML document under deploy/kubernetes, by file.
func kubeDocs(t *testing.T) map[string][]map[string]any {
	t.Helper()
	docs := map[string][]map[string]any{}
	err := filepath.WalkDir(kubeDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".yaml" {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		dec := yaml.NewDecoder(bytes.NewReader(b))
		for {
			var doc map[string]any
			if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Errorf("%s doesn't parse: %v", path, err)
				break
			}
			docs[path] = append(docs[path], doc)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return docs
}

// kubeObject returns the document of kind named name, failing when there isn't one.
func kubeObject(t *testing.T, docs map[string][]map[string]any, kind, name string) map[string]any {
	t.Helper()
	for _, ds := range docs {
		for _, d := range ds {
			if d["kind"] == kind && dig(d, "metadata", "name") == name {
				return d
			}
		}
	}
	t.Fatalf("no %s %s in %s", kind, name, kubeDir)
	return nil
}

// dig follows keys and list indexes into a parsed document.
func dig(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			l, _ := v.([]any)
			if k >= len(l) {
				return nil
			}
			v = l[k]
		}
	}
	return v
}

// TestKubernetesManifests checks the manifests against what Detective is: the files parse and each kustomization
// names files that exist, none of them a directory it's inside; the configuration loads; the container's port, probes, user, config path and mounts match
// the image and the configuration; the Secret's instructions cover every secret file the configuration names; and
// the PrometheusRule is the shipped rules.
func TestKubernetesManifests(t *testing.T) {
	docs := kubeDocs(t)
	for path, ds := range docs {
		if filepath.Base(path) != "kustomization.yaml" {
			continue
		}
		dir := filepath.Dir(path)
		var names []string
		for _, key := range []string{"resources", "components"} {
			list, _ := dig(ds[0], key).([]any)
			for _, r := range list {
				names = append(names, r.(string))
			}
		}
		gens, _ := dig(ds[0], "configMapGenerator").([]any)
		for _, g := range gens {
			for _, f := range dig(g, "files").([]any) {
				names = append(names, f.(string))
			}
		}
		for _, n := range names {
			if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
				t.Errorf("%s names %s, which doesn't exist", path, n)
			}
			// kustomize refuses a resource whose directory holds the kustomization naming it.
			if rel, err := filepath.Rel(filepath.Join(dir, n), dir); err == nil && !strings.HasPrefix(rel, "..") {
				t.Errorf("%s names %s, a directory it's inside: kustomize refuses the cycle", path, n)
			}
		}
	}

	cfg, err := config.Load(filepath.Join(kubeDir, "base", "detective.yaml"))
	if err != nil {
		t.Fatalf("detective.yaml doesn't load: %v", err)
	}
	_, port, _ := net.SplitHostPort(cfg.Server.Listen)

	pod := dig(kubeObject(t, docs, "Deployment", "detective"), "spec", "template", "spec")
	c := dig(pod, "containers", 0)
	if dig(c, "image") != "ghcr.io/scrin/detective" {
		t.Errorf("image %v, want ghcr.io/scrin/detective (the tag is the kustomization's)", dig(c, "image"))
	}
	if p := strconv.Itoa(dig(c, "ports", 0, "containerPort").(int)); p != port || dig(c, "ports", 0, "name") != "http" {
		t.Errorf("container port %s, want server.listen's %s, named http", p, port)
	}
	for _, probe := range []string{"livenessProbe", "readinessProbe"} {
		if dig(c, probe, "httpGet", "path") != "/healthz" || dig(c, probe, "httpGet", "port") != "http" {
			t.Errorf("%s %v, want /healthz on http", probe, dig(c, probe))
		}
	}
	dockerfile, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	user := regexp.MustCompile(`(?m)^USER (\d+):`).FindSubmatch(dockerfile)
	if user == nil || strconv.Itoa(dig(pod, "securityContext", "runAsUser").(int)) != string(user[1]) {
		t.Errorf("runAsUser %v, want the image's user %s", dig(pod, "securityContext", "runAsUser"), user)
	}
	if args := dig(c, "args"); !reflect.DeepEqual(args, []any{"run", "--config", "/etc/detective/detective.yaml"}) {
		t.Errorf("args %v, want run with /etc/detective/detective.yaml", args)
	}
	mounts := map[string]string{}
	for _, m := range dig(c, "volumeMounts").([]any) {
		mounts[dig(m, "name").(string)] = dig(m, "mountPath").(string)
	}
	if mounts["config"] != "/etc/detective" || mounts["secrets"] != "/run/secrets" {
		t.Errorf("mounts %v, want the config at /etc/detective and the secrets at /run/secrets", mounts)
	}
	if port := dig(kubeObject(t, docs, "Service", "detective"), "spec", "ports", 0, "targetPort"); port != "http" {
		t.Errorf("the Service's target port %v, want http", port)
	}

	// Every secret file the configuration names is in the Secret's instructions.
	conf, err := os.ReadFile(filepath.Join(kubeDir, "base", "detective.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	readme, err := os.ReadFile(filepath.Join(kubeDir, "secrets.example", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(conf), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for _, m := range regexp.MustCompile(`/run/secrets/([\w.-]+)`).FindAllStringSubmatch(line, -1) {
			if !strings.Contains(string(readme), "--from-file="+m[1]) {
				t.Errorf("secrets.example/README.md's command doesn't add %s, which detective.yaml reads", m[1])
			}
		}
	}

	// The PrometheusRule is the shipped rules.
	rules, err := os.ReadFile("../../deploy/prometheus/detective-rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var shipped map[string]any
	if err := yaml.Unmarshal(rules, &shipped); err != nil {
		t.Fatal(err)
	}
	got := dig(kubeObject(t, docs, "PrometheusRule", "detective"), "spec", "groups")
	if !reflect.DeepEqual(got, shipped["groups"]) {
		t.Error("components/prometheus-operator/prometheusrule.yaml differs from deploy/prometheus/detective-rules.yaml: copy the rules over")
	}
	if groups, _ := got.([]any); len(groups) == 0 {
		t.Error("the PrometheusRule has no groups")
	}
}
