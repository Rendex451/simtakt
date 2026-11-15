// Package project управляет версиями проектов и воспроизведением политик.
package project

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"aura-mngr/internal/k8s/podspec"
	"aura-mngr/internal/service/asset"
	"aura-mngr/internal/service/job"
	"gopkg.in/yaml.v3"
)

const CartpoleAdapter = "cartpole-rsl-rl-v1"

var projectName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,47}[A-Za-z0-9]$|^[A-Za-z0-9]$`)

type Manifest struct {
	SchemaVersion   int                  `json:"schema_version" yaml:"schema_version"`
	Name            string               `json:"name" yaml:"name"`
	Image           string               `json:"image" yaml:"image"`
	SimVersion      string               `json:"sim_version" yaml:"sim_version"`
	Command         []string             `json:"command" yaml:"command"`
	EnvVars         map[string]string    `json:"env_vars" yaml:"env_vars"`
	Assets          []string             `json:"assets" yaml:"assets"`
	Datasets        []string             `json:"datasets" yaml:"datasets"`
	RequiredFiles   []string             `json:"required_files" yaml:"required_files"`
	Seed            int64                `json:"seed" yaml:"seed"`
	PlaybackAdapter string               `json:"playback_adapter" yaml:"playback_adapter"`
	SecretRefs      map[string]SecretRef `json:"secret_refs" yaml:"secret_refs"`
}

type SecretRef struct {
	Name string `json:"name" yaml:"name"`
	Key  string `json:"key" yaml:"key"`
}

func ParseManifest(body []byte) (Manifest, error) {
	var m Manifest
	d := yaml.NewDecoder(bytes.NewReader(body))
	d.KnownFields(true)
	if err := d.Decode(&m); err != nil {
		return m, fmt.Errorf("%w: aura.yaml: %v", job.ErrInvalid, err)
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return m, fmt.Errorf("%w: expected one YAML document", job.ErrInvalid)
	}
	return m, m.Validate()
}
func (m Manifest) Validate() error {
	invalid := func(s string) error { return fmt.Errorf("%w: %s", job.ErrInvalid, s) }
	if m.SchemaVersion != 1 {
		return invalid("schema_version must be 1")
	}
	if !projectName.MatchString(m.Name) {
		return invalid("invalid project name")
	}
	if len(m.Command) == 0 {
		return invalid("command is required")
	}
	if m.Seed < 0 || m.Seed > 2147483647 {
		return invalid("seed must be between 0 and 2147483647")
	}
	if m.PlaybackAdapter != "" && m.PlaybackAdapter != CartpoleAdapter {
		return invalid("unsupported playback_adapter")
	}
	if m.PlaybackAdapter == CartpoleAdapter && m.SimVersion != "5.1.0" {
		return invalid("Cartpole playback requires sim_version 5.1.0")
	}
	if err := podspec.ValidatePrefixes(m.Assets); err != nil {
		return invalid(err.Error())
	}
	if err := podspec.ValidatePrefixes(m.Datasets); err != nil {
		return invalid(err.Error())
	}
	for _, p := range m.RequiredFiles {
		if err := asset.ValidateKey(p); err != nil {
			return invalid(err.Error())
		}
	}
	// Значения секретов доступны контейнеру через SecretKeyRef.
	for key := range m.EnvVars {
		upper := strings.ToUpper(key)
		if strings.Contains(upper, "PASSWORD") || strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") || strings.Contains(upper, "ACCESS_KEY") {
			return invalid("use secret_refs for " + key)
		}
	}
	for key, ref := range m.SecretRefs {
		if ref.Name == "" || ref.Key == "" {
			return invalid("secret reference name and key are required")
		}
		if _, ok := m.EnvVars[key]; ok {
			return invalid("duplicate environment variable " + key)
		}
	}
	return nil
}
func DecodeManifest(body json.RawMessage) (Manifest, error) {
	var m Manifest
	err := json.Unmarshal(body, &m)
	if err != nil {
		return m, err
	}
	return m, m.Validate()
}
