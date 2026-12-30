package recstore

import (
	"net/url"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPlace(t *testing.T) {
	t.Parallel()
	for endpoint, want := range map[string]string{
		"":                           "bucket",
		"://":                        "bucket",
		"http://minio:9000":          "http://minio:9000/bucket",
		"https://s3.example.test/x/": "https://s3.example.test/x/bucket",
		(&url.URL{Scheme: "https", User: url.UserPassword("user", "secret"), Host: "s3.example.test", RawQuery: "token=secret"}).String(): "https://s3.example.test/bucket",
	} {
		assert.Equal(t, want, (&S3{endpoint: endpoint, bucket: "bucket"}).Place(), endpoint)
	}
	dir := t.TempDir()
	assert.Equal(t, dir, NewFS(dir).Place())
	assert.Equal(t, dir, NewFS(dir).WithPrefix("orgs/").(*FS).Place())
	assert.True(t, filepath.IsAbs(NewFS("data").Place()))
}
