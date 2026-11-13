package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	pconfig "github.com/prometheus/common/config"
	"go.yaml.in/yaml/v3"
)

// EvalVariant is one way of triaging that `detective eval` compares: a model on an endpoint, and a prompt.
type EvalVariant struct {
	Name string `yaml:"name"`
	// LLM is a whole llm section, such as another provider's. Without it, the config's llm section is used, with
	// Model, when given, as its model.
	LLM   *LLM   `yaml:"llm"`
	Model string `yaml:"model"`
	// Prompt is a file holding a triage prompt to use instead of the built-in one.
	Prompt string `yaml:"prompt"`
}

// LoadVariants reads a variants file for `detective eval`: a list under variants. base is the config's llm section,
// which a variant without its own starts from; relative paths in the file are relative to the file. Each variant
// comes back with its LLM set.
func LoadVariants(path string, base *LLM) ([]EvalVariant, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var file struct {
		Variants []EvalVariant `yaml:"variants"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&file); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %s", path, goTypeRE.ReplaceAllString(err.Error(), ""))
	}
	if len(file.Variants) == 0 {
		return nil, fmt.Errorf("%s: no variants to compare; give a list of them under variants", path)
	}
	dir := filepath.Dir(path)
	seen := map[string]bool{}
	var errs []error
	for i := range file.Variants {
		v := &file.Variants[i]
		field := fmt.Sprintf("%s: variants[%d]", path, i)
		switch {
		case v.LLM != nil && v.Model != "":
			errs = append(errs, fmt.Errorf("%s: set either llm or model, not both", field))
			continue
		case v.LLM != nil:
			v.LLM.APIKeyFile = pconfig.JoinDir(dir, v.LLM.APIKeyFile)
			v.LLM.HTTPConfig.SetDirectory(dir)
			if err := v.LLM.validate(); err != nil {
				errs = append(errs, fmt.Errorf("%s.llm: %w", field, err))
				continue
			}
		case base == nil:
			errs = append(errs, fmt.Errorf("%s: the config has no llm section to start from; give this variant its own llm", field))
			continue
		default:
			l := *base
			if v.Model != "" {
				l.Model = v.Model
			}
			v.LLM = &l
		}
		if v.Prompt != "" {
			v.Prompt = pconfig.JoinDir(dir, v.Prompt)
		}
		if v.Name == "" {
			v.Name = v.LLM.Model
		}
		if seen[v.Name] {
			errs = append(errs, fmt.Errorf("%s: name %q used twice; give the variants different names", field, v.Name))
		}
		seen[v.Name] = true
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return file.Variants, nil
}
