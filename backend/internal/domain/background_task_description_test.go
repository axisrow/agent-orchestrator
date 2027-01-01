package domain

import (
	"strings"
	"testing"
)

func TestBasicTaskDescriptionRules(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"npm run dev", "npm run dev"},
		{`curl --authorization=Bearer abc --authorization=Basic def`, `curl --authorization=[redacted] --authorization=[redacted]`},
		{`deploy --githubToken abc --myPassword=secret`, `deploy --githubToken [redacted] --myPassword=[redacted]`},
		{`deploy --github-token ghp_abc123 --openai-api-key sk-secret --db-password hunter2`, `deploy --github-token [redacted] --openai-api-key [redacted] --db-password [redacted]`},
		{`deploy --github-token=ghp_abc123 --openai-api-key=sk-secret --db-password=hunter2`, `deploy --github-token=[redacted] --openai-api-key=[redacted] --db-password=[redacted]`},
		{`git clone https://ghp_abc123@github.com/o/r.git`, `git clone https://[redacted]@github.com/o/r.git`},
		{`sort --sort-key=name --primary-key id`, `sort --sort-key=name --primary-key id`},
		{`sort --sort-key name --primary-key=id`, `sort --sort-key name --primary-key=id`},
		{`docker run -u 1000:1000 img`, `docker run -u [redacted] img`},
		{`python -u -m http.server 8765`, `python -u -m http.server 8765`},
		{`git push -u origin main`, `git push -u origin main`},
		{`sort -u file`, `sort -u file`},
		{`git add -u .`, `git add -u .`},
		{`docker run -u 1000 img`, `docker run -u 1000 img`},
		{`tool --user alice --user=1000`, `tool --user alice --user=1000`},
		{`https://example.com?to=a@b.com https://example.com#user:pass@host`, `https://example.com?to=a@b.com https://example.com#user:pass@host`},
		{`https://alice@example.com/path`, `https://[redacted]@example.com/path`},
		{`tool --bypass checks --sort-key name --monkey banana`, `tool --bypass checks --sort-key name --monkey banana`},
		{`tool --api-key abc --access-token def`, `tool --api-key [redacted] --access-token [redacted]`},
		{`Authorization=Bearer abc Authorization=Basic def Authorization=token ghi`, `Authorization=[redacted] Authorization=[redacted] Authorization=[redacted]`},
		{`curl -u user:pass --user='user:pass word' --user=user:secret`, `curl -u [redacted] --user=[redacted] --user=[redacted]`},
		{`tool --password hunter2 --token=abc --credential 'with spaces'`, `tool --password [redacted] --token=[redacted] --credential [redacted]`},
		{`curl -H 'Authorization: Basic dXNlcjpwYXNz' -H "Authorization: token ghp_abc"`, `curl -H 'Authorization: Basic [redacted]' -H "Authorization: token [redacted]"`},
		{`DB_PASS=x DB_PWD=y CREDENTIAL=z`, `DB_PASS=[redacted] DB_PWD=[redacted] CREDENTIAL=[redacted]`},
		{`postgres://user:pass@host/db curl -u user:pass --user "user:pass word"`, `postgres://[redacted]@host/db curl -u [redacted] --user [redacted]`},
		{`set "API_KEY=x" && echo ok`, `set "API_KEY=[redacted]" && echo ok`},
		{`set "API_KEY=has spaces"`, `set "API_KEY=[redacted]"`},
		{"cmd /c \"set AO_TEST_TOKEN=sk-test-123 && ping host\"", "cmd /c \"set AO_TEST_TOKEN=[redacted] && ping host\""},
		{`API_KEY="has spaces" SECRET='other value' PASSWORD=hidden`, `API_KEY=[redacted] SECRET=[redacted] PASSWORD=[redacted]`},
		{"curl -H 'Authorization: Bearer abc.def-123'", "curl -H 'Authorization: Bearer [redacted]'"},
		{"one\n\t two\u202ethree\u200b", "one twothree"},
		{strings.Repeat("界", 250), strings.Repeat("界", 239) + "…"},
	} {
		if got := shortenDescription(redactTaskCredentials(descriptionLine(tc.input))); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestSanitizeTaskDescriptionCustomCredentialFlags(t *testing.T) {
	for _, prefix := range []string{"github", "openai-api", "db", "vendor-subsystem", "custom_service"} {
		for _, suffix := range []string{"key", "token", "secret", "password", "passwd", "credential"} {
			for _, separator := range []string{" ", "="} {
				flag := "--" + prefix + "-" + suffix + separator
				input, want := "deploy "+flag+"supersecret", "deploy "+flag+"[redacted]"
				if got := SanitizeTaskDescription(input); got != want || SanitizeTaskDescription(got) != got {
					t.Errorf("%q: got %q, want %q (idempotent)", input, got, want)
				}
			}
		}
	}
}

func TestSanitizeTaskDescriptionStrict(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`API_KEY=abc deploy --token def up`, `API_KEY=[redacted] deploy --token [redacted] up`},
		{`echo "it's ok" && npm run dev`, `echo "it's ok" && npm run dev`},
		{`PASSWORD="abc\"def ghi" npm run dev`, `PASSWORD=[redacted]`},
		{`deploy --api-key 'a b'c up`, `deploy --api-key [redacted]`},
		{`curl -u "user:pa\"ss word" host`, `curl -u [redacted]`},
		{`TOKEN="a b""c d" run`, `TOKEN=[redacted]`},
		{`TOKEN=ab\ cd run`, `TOKEN=[redacted]`},
		{`TOKEN=$(echo ab cd) run`, `TOKEN=[redacted]`},
		{`env "TOKEN=abc def" run`, `env "TOKEN=[redacted]`},
		{`printf '"' ; TOKEN="abc"" def" run`, `printf '"' ; TOKEN=[redacted]`},
		{`set "PASSWORD=abc" def ghi"`, `set "PASSWORD=[redacted]`},
		{`docker run --env="TOKEN=abc def" image`, `docker run --env="TOKEN=[redacted]`},
		{`docker run --env=TOKEN=abc --password def image`, `docker run --env=TOKEN=[redacted]`},
		{`list --sort-key "name" --env=MODE=dev`, `list --sort-key "name" --env=MODE=dev`},
		{`TOKEN="abc def; API_KEY=xyz`, `TOKEN=[redacted]`},
		{`deploy --api-key "abc def; API_KEY=xyz`, `deploy --api-key [redacted]`},
		{`curl -u "user:pa ss; API_KEY=xyz`, `curl -u [redacted]`},
		{`curl -H "x-api-key: abc" host`, `curl -H "x-api-key: [redacted]`},
		{`curl -H 'Private-Token: abc' host`, `curl -H 'Private-Token: [redacted]`},
		{`curl -H "Cookie: session=abc" host`, `curl -H "Cookie: [redacted]`},
		{`http host X-Auth-Token:abc`, `http host X-Auth-Token:[redacted]`},
		{`curl -H Authorization:Bearer abc`, `curl -H Authorization:Bearer [redacted]`},
		{`GITHUB_PAT=abc npm run dev`, `GITHUB_PAT=[redacted]`},
		{`echo ghp_abc | gh auth login`, `echo [redacted]`},
		{`wget "https://host/f?X-Amz-Signature=abc"`, `wget "https://host/f?X-Amz-Signature=[redacted]`},
		{`Fix auth: run COMPAT=1 test:auth:unit on keycloak:26`, `Fix auth: run COMPAT=1 test:auth:unit on keycloak:26`},
	} {
		if got := SanitizeTaskDescription(tc.input); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestTaskDescriptionStandardCredentialHeaders(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`curl -H 'X-API-Key: REVIEW_SENTINEL' https://example.invalid`, `curl -H 'X-API-Key: [redacted]`},
		{`curl --header="X-API-KEY: REVIEW_SENTINEL two words" https://example.invalid`, `curl --header="X-API-KEY: [redacted]`},
		{`curl -H 'Private-Token: REVIEW_SENTINEL rest' host`, `curl -H 'Private-Token: [redacted]`},
		{`curl --oauth2-bearer REVIEW_SENTINEL https://example.invalid`, `curl --oauth2-Bearer [redacted] https://example.invalid`},
		{`curl -H 'Authorization: Bearer REVIEW_SENTINEL' https://example.invalid`, `curl -H 'Authorization: Bearer [redacted]`},
		{`Fix auth: run COMPAT=1 on keycloak:26`, `Fix auth: run COMPAT=1 on keycloak:26`},
	} {
		got := SanitizeTaskDescription(tc.input)
		if got != tc.want || strings.Contains(got, "REVIEW_SENTINEL") {
			t.Fatalf("got %q want %q", got, tc.want)
		}
	}
}

func TestTaskDescriptionSensitiveOptionsMaya(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`deploy --authorization Basic MARKER_TEST_ONLY`, `deploy --authorization [redacted]`},
		{`curl --proxy-user user:MARKER_TEST_ONLY https://host.invalid`, `curl --proxy-user [redacted]`},
		{`curl --cookie 'session=MARKER_TEST_ONLY' https://host.invalid`, `curl --cookie [redacted]`},
		{`deploy --AUTHORIZATION=Digest MARKER_TEST_ONLY`, `deploy --AUTHORIZATION=[redacted]`},
		{`curl --proxy-user="user:MARKER_TEST_ONLY more" host`, `curl --proxy-user=[redacted]`},
		{`curl --COOKIE='session=MARKER_TEST_ONLY more' host`, `curl --COOKIE=[redacted]`},
		{`curl --cookie-jar /tmp/fixture.txt https://host.invalid`, `curl --cookie-jar /tmp/fixture.txt https://host.invalid`},
		{`deploy --authorization-mode manual --proxy-user-agent test`, `deploy --authorization-mode manual --proxy-user-agent test`},
		{`npm run dev`, `npm run dev`},
	} {
		got := SanitizeTaskDescription(tc.input)
		if got != tc.want || strings.Contains(got, "MARKER_TEST_ONLY") || SanitizeTaskDescription(got) != got {
			t.Errorf("got %q want %q", got, tc.want)
		}
	}
}
