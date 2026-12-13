// Package templatex renders strict Go templates and transforms Quadlet container units.
package templatex

import (
	"bytes"
	"fmt"
	"strings"
	// templatex renders non-HTML Linux config and Quadlet unit files.
	// nosemgrep: go.lang.security.audit.xss.import-text-template.import-text-template
	"text/template"
)

// RenderData holds variables exposed to stack templates and cross-stack drop templates.
type RenderData struct {
	Stack    string
	User     string
	UID      int
	GID      int
	Home     string
	Vars     map[string]string
	HostVars map[string]string
}

// Render parses and executes a Go text/template with strict missing-key checking.
func Render(name string, src []byte, data RenderData) ([]byte, error) {
	funcs := template.FuncMap{
		"replace": strings.ReplaceAll,
	}
	tmpl, err := template.New(name).Funcs(funcs).Option("missingkey=error").Parse(string(src))
	if err != nil {
		return nil, fmt.Errorf("parse template %s: %w", name, err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("render template %s: %w", name, err)
	}
	return buf.Bytes(), nil
}

// InjectPodmanAutoUpdate inserts AutoUpdate=registry into a Quadlet container unit.
// If AutoUpdate= is already present in [Container], the content returns unchanged.
func InjectPodmanAutoUpdate(unitContent []byte) ([]byte, error) {
	crlf := bytes.Contains(unitContent, []byte("\r\n"))
	lines := strings.Split(string(unitContent), "\n")

	inContainer := false
	pullIdx := -1
	imageIdx := -1
	for i, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inContainer = line == "[Container]"
			continue
		}
		if !inContainer {
			continue
		}
		if strings.HasPrefix(line, "AutoUpdate=") {
			return unitContent, nil
		}
		if line == "Pull=missing" && pullIdx == -1 {
			pullIdx = i
		}
		if strings.HasPrefix(line, "Image=") && imageIdx == -1 {
			imageIdx = i
		}
	}

	insertAfter := pullIdx
	if insertAfter < 0 {
		insertAfter = imageIdx
	}
	if insertAfter < 0 {
		return nil, fmt.Errorf("container unit does not contain Pull=missing or Image= in [Container]")
	}

	injectLine := "AutoUpdate=registry"
	if crlf {
		injectLine += "\r"
	}
	updated := make([]string, 0, len(lines)+1)
	updated = append(updated, lines[:insertAfter+1]...)
	updated = append(updated, injectLine)
	updated = append(updated, lines[insertAfter+1:]...)
	return []byte(strings.Join(updated, "\n")), nil
}
