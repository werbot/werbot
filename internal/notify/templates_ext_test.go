package notify

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddTemplate(t *testing.T) {
	const name = "t.alert"
	t.Cleanup(func() { removeTemplate(name) })
	var wg sync.WaitGroup
	wg.Go(func() { // Render runs while a module registers its template
		for range 100 {
			_, _, err := Render("invite", map[string]string{"url": "u", "org": "o", "inviter": "i"})
			assert.NoError(t, err)
		}
	})
	require.NoError(t, AddTemplate(name, "Alert on {{.resource}}\nnow", `{{define "content"}}<p>{{.resource}}</p>{{end}}`))
	wg.Wait()

	subj, html, err := Render(name, map[string]string{"resource": "db <1>"})
	require.NoError(t, err)
	assert.Equal(t, "Alert on db <1> now", subj, "subject is plain text without line breaks")
	assert.Contains(t, html, "<p>db &lt;1&gt;</p>")
	assert.Contains(t, html, "Werbot", "inside the core layout")
	_, _, err = Render(name, map[string]string{})
	assert.Error(t, err, "a missing key fails")

	require.NoError(t, AddTemplate(name, "Alert on {{.resource}}\nnow", `{{define "content"}}<p>{{.resource}}</p>{{end}}`), "the same again")
	assert.ErrorContains(t, AddTemplate(name, "x", `{{define "content"}}x{{end}}`), "already registered")
	assert.ErrorContains(t, AddTemplate("invite", "x", `{{define "content"}}x{{end}}`), "already registered")
	assert.Error(t, AddTemplate("t.bad", "{{", `{{define "content"}}x{{end}}`), "bad subject")
	assert.Error(t, AddTemplate("t.bad", "x", `{{define "content"}}{{`), "bad html")
	assert.ErrorContains(t, AddTemplate("t.bad", "x", `<p>no content</p>`), `"content"`)
	_, _, err = Render("t.bad", nil)
	assert.ErrorContains(t, err, "unknown template", "a failed AddTemplate registers nothing")
}

func TestEnqueueTxWhileAddTemplate(t *testing.T) {
	const name = "t.queued"
	t.Cleanup(func() { removeTemplate(name) })
	var wg sync.WaitGroup
	wg.Go(func() { // EnqueueTx looks the template up while a module registers one
		for range 100 {
			assert.ErrorContains(t, (&Queue{}).EnqueueTx(t.Context(), nil, "a@example.com", "nope", nil), "unknown template")
		}
	})
	require.NoError(t, AddTemplate(name, "x", `{{define "content"}}x{{end}}`))
	wg.Wait()
}

// removeTemplate unregisters the module template name.
func removeTemplate(name string) {
	mu.Lock()
	defer mu.Unlock()
	delete(templates, name)
	delete(moduleTemplates, name)
}
