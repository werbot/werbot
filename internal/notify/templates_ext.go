package notify

import (
	"fmt"
	"html/template"
	"strings"
	ttemplate "text/template"
)

// moduleTemplate is a template AddTemplate registered: its parsed subject
// and its source.
type moduleTemplate struct {
	subject *ttemplate.Template
	src     [2]string
}

// moduleTemplates are the templates AddTemplate registered.
var moduleTemplates = map[string]moduleTemplate{}

// AddTemplate registers the module template name: subject is a text/template,
// html an html/template that defines "content" inside the core layout; both
// fail on a missing key. Call it before the email workers start. A name
// already registered, core ones included, is an error, unless AddTemplate
// registered it with the same subject and html (several servers in one
// process).
func AddTemplate(name, subject, html string) error {
	st, err := ttemplate.New(name).Option("missingkey=error").Parse(subject)
	if err != nil {
		return fmt.Errorf("notify: template %s: subject: %w", name, err)
	}
	ht, err := template.ParseFS(templateFS, "templates/base.html")
	if err != nil {
		return fmt.Errorf("notify: template %s: %w", name, err)
	}
	if _, err := ht.New(name).Parse(html); err != nil {
		return fmt.Errorf("notify: template %s: html: %w", name, err)
	}
	if ht.Lookup("content") == nil {
		return fmt.Errorf(`notify: template %s: html defines no "content"`, name)
	}
	mu.Lock()
	defer mu.Unlock()
	src := [2]string{subject, html}
	if mt, ok := moduleTemplates[name]; ok && mt.src == src {
		return nil
	}
	if _, ok := templates[name]; ok {
		return fmt.Errorf("notify: template %q already registered", name)
	}
	templates[name] = ht.Option("missingkey=error")
	moduleTemplates[name] = moduleTemplate{subject: st, src: src}
	return nil
}

// subjectOf renders the subject of the registered template name.
func subjectOf(name string, data map[string]string) (string, error) {
	mu.RLock()
	core, mod := subjects[name], moduleTemplates[name]
	mu.RUnlock()
	if mod.subject == nil {
		return core(data), nil
	}
	var b strings.Builder
	if err := mod.subject.Execute(&b, data); err != nil {
		return "", fmt.Errorf("notify: render %s subject: %w", name, err)
	}
	return b.String(), nil
}
