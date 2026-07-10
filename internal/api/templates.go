package api

import (
	"fmt"
	"html/template"
	"net/http"
	"strings"

	"saver/internal/registry"
)

type optionView struct {
	Value    string
	Label    string
	Selected bool
}

type architectureView struct {
	Disabled bool
	Options  []optionView
}

type platformPanelView struct {
	RootDigest       string
	EncodedPlatforms string
	Reference        string
	ShortDigest      string
	MediaType        string
	ShortMediaType   string
	ShowOSPrompt     bool
	OSOptions        []optionView
	Architecture     architectureView
}

var responseTemplates = template.Must(template.New("responses").Parse(`
{{define "architecture"}}
<label for="platform">CPU architecture</label>
<select id="platform" name="platform"{{if .Disabled}} disabled{{end}}>
  <option value="">Choose architecture</option>
  {{range .Options}}<option value="{{.Value}}"{{if .Selected}} selected{{end}}>{{.Label}}</option>{{end}}
</select>
{{end}}

{{define "platform-panel"}}
<div class="platform-result">
  <input type="hidden" name="rootDigest" value="{{.RootDigest}}">
  <input id="platforms-data" type="hidden" name="platforms" value="{{.EncodedPlatforms}}" form="platform-options-form">

  <div class="image-meta">
    <div class="meta-row">
      <span>Image</span>
      <strong title="{{.Reference}}">{{.Reference}}</strong>
    </div>
    <div class="meta-row">
      <span>Digest</span>
      <code title="{{.RootDigest}}">{{.ShortDigest}}</code>
    </div>
    <div class="meta-row">
      <span>Type</span>
      <code title="{{.MediaType}}">{{.ShortMediaType}}</code>
    </div>
  </div>

  <div class="selector-grid">
    <div>
      <label for="os">Operating system</label>
      <select id="os" name="os" form="platform-options-form" hx-post="/platform-options" hx-include="#platforms-data" hx-params="os,platforms" hx-target="#architecture-field" hx-swap="innerHTML">
        {{if .ShowOSPrompt}}<option value="">Choose OS</option>{{end}}
        {{range .OSOptions}}<option value="{{.Value}}"{{if .Selected}} selected{{end}}>{{.Label}}</option>{{end}}
      </select>
    </div>
    <div id="architecture-field">
      {{template "architecture" .Architecture}}
    </div>
  </div>
  <button class="primary" type="submit" formaction="/downloads" formmethod="post" data-download-button disabled>Download .tar</button>
</div>
{{end}}

{{define "error-fragment"}}
<div class="error" role="alert">
  {{.}}
</div>
{{end}}

{{define "error-page"}}<!doctype html>
<html lang="en">
  <head>
    <meta charset="utf-8">
    <meta name="viewport" content="width=device-width,initial-scale=1">
    <title>Image Saver</title>
    <link rel="stylesheet" href="/assets/app.css">
  </head>
  <body>
    <main class="error-page">
      <div class="error" role="alert">
        {{.}}
      </div>
      <p>
        <a href="/">Back to Image Saver</a>
      </p>
    </main>
  </body>
</html>{{end}}
`))

func renderPlatformPanel(result *registry.Inspection) (string, error) {
	selectedOS := ""
	selectedPlatform := ""
	if len(result.Platforms) == 1 {
		selectedOS = result.Platforms[0].OS
		selectedPlatform = encodePlatform(result.Platforms[0])
	}
	view := platformPanelView{
		RootDigest:       result.RootDigest,
		EncodedPlatforms: encodePlatforms(result.Platforms),
		Reference:        result.Reference,
		ShortDigest:      shortDigest(result.RootDigest),
		MediaType:        result.MediaType,
		ShortMediaType:   shortMediaType(result.MediaType),
		ShowOSPrompt:     selectedOS == "",
		Architecture:     buildArchitectureView(result.Platforms, selectedOS, selectedPlatform),
	}
	for _, os := range uniqueOS(result.Platforms) {
		view.OSOptions = append(view.OSOptions, optionView{Value: os, Label: os, Selected: os == selectedOS})
	}
	return renderResponseTemplate("platform-panel", view)
}

func renderArchitecture(platforms []registry.Platform, selectedOS, selectedPlatform string) (string, error) {
	return renderResponseTemplate("architecture", buildArchitectureView(platforms, selectedOS, selectedPlatform))
}

func buildArchitectureView(platforms []registry.Platform, selectedOS, selectedPlatform string) architectureView {
	view := architectureView{Disabled: selectedOS == ""}
	for _, platform := range platforms {
		if platform.OS != selectedOS {
			continue
		}
		value := encodePlatform(platform)
		view.Options = append(view.Options, optionView{
			Value: value, Label: platformLabel(platform), Selected: value == selectedPlatform,
		})
	}
	return view
}

func renderResponseTemplate(name string, value any) (string, error) {
	var output strings.Builder
	if err := responseTemplates.ExecuteTemplate(&output, name, value); err != nil {
		return "", fmt.Errorf("render %s template: %w", name, err)
	}
	return output.String(), nil
}

func (h *Handler) writeInlineError(w http.ResponseWriter, status int, message string) {
	fragment, err := renderResponseTemplate("error-fragment", message)
	if err != nil {
		h.templateError(w, err)
		return
	}
	writeFragment(w, status, fragment)
}

func (h *Handler) writeErrorPage(w http.ResponseWriter, status int, message string) {
	page, err := renderResponseTemplate("error-page", message)
	if err != nil {
		h.templateError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = strings.NewReader(page).WriteTo(w)
}

func (h *Handler) templateError(w http.ResponseWriter, err error) {
	h.logger.Error("failed to render response template", "error", err)
	http.Error(w, "The response could not be rendered.", http.StatusInternalServerError)
}
