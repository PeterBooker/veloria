package page

import (
	"html"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"veloria/internal/ui"
)

var (
	selfHostingRe = regexp.MustCompile(`(?s)<section id="self-hosting".*?</section>`)
	codeBlockRe   = regexp.MustCompile(`(?s)<code>(.*?)</code>`)
	portMappingRe = regexp.MustCompile(`(?m)^\s*-\s*"?([0-9.:]+:[0-9]+)"?\s*$`)
	composeCredRe = regexp.MustCompile(`(?m)^\s*(POSTGRES_PASSWORD|MINIO_ROOT_USER|MINIO_ROOT_PASSWORD):\s*(.*)$`)
	envSecretRe   = regexp.MustCompile(`(?m)^(DB_PASSWORD|S3_ACCESS_KEY|S3_SECRET_KEY|SESSION_SECRET)=(.*)$`)
	requiredVarRe = regexp.MustCompile(`^\$\{[A-Z0-9_]+:\?`)
)

func selfHostingCodeBlocks(t *testing.T) []string {
	t.Helper()
	section := selfHostingRe.FindString(render(t, Docs(ui.PageData{})))
	require.NotEmpty(t, section)

	var blocks []string
	for _, m := range codeBlockRe.FindAllStringSubmatch(section, -1) {
		blocks = append(blocks, html.UnescapeString(m[1]))
	}
	return blocks
}

func TestDocsSelfHosting_PortsBoundToLoopback(t *testing.T) {
	var mappings []string
	for _, block := range selfHostingCodeBlocks(t) {
		for _, m := range portMappingRe.FindAllStringSubmatch(block, -1) {
			mappings = append(mappings, m[1])
		}
	}

	require.NotEmpty(t, mappings)
	for _, m := range mappings {
		assert.True(t, strings.HasPrefix(m, "127.0.0.1:"), "port mapping %q is published on every interface", m)
	}
}

func TestDocsSelfHosting_NoFixedCredentials(t *testing.T) {
	var composeCreds, envSecrets int
	for _, block := range selfHostingCodeBlocks(t) {
		assert.NotContains(t, block, "minioadmin")

		for _, m := range composeCredRe.FindAllStringSubmatch(block, -1) {
			composeCreds++
			assert.Regexp(t, requiredVarRe, m[2], "%s must come from a required variable", m[1])
		}
		for _, m := range envSecretRe.FindAllStringSubmatch(block, -1) {
			envSecrets++
			if m[1] == "S3_ACCESS_KEY" && !strings.HasPrefix(m[2], "<") {
				continue
			}
			generated := strings.HasPrefix(m[2], "$(openssl rand ")
			placeholder := strings.HasPrefix(m[2], "<") && strings.HasSuffix(m[2], ">")
			assert.True(t, generated || placeholder, "%s=%s is a fixed value", m[1], m[2])
		}
	}

	assert.Equal(t, 3, composeCreds)
	assert.NotZero(t, envSecrets)
}

func TestDocsSelfHosting_SSLDisabledOnlyOnLoopback(t *testing.T) {
	for _, block := range selfHostingCodeBlocks(t) {
		if !strings.Contains(block, "ENV=production") || !strings.Contains(block, "DB_SSLMODE=disable") {
			continue
		}
		assert.Contains(t, block, "DB_HOST=127.0.0.1")
		assert.Regexp(t, `(?m)^#.*127\.0\.0\.1`, block, "the example must say why TLS is off")
	}
}
