/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package recording

import (
	"testing"
	"time"
)

func TestDirRoundTrip(t *testing.T) {
	ref := RunRef{Namespace: "konveyor-tackle", Name: "cve-remediator-abc123", UID: "7f3a0c2e-7d1a-4c3b-9e7a-2a4f1f0d9c11"}
	dir := ref.Dir()
	if dir != "agentruns/konveyor-tackle/cve-remediator-abc123-7f3a0c2e-7d1a-4c3b-9e7a-2a4f1f0d9c11/" {
		t.Fatalf("Dir = %q", dir)
	}
	got, ok := ParseDir(dir)
	if !ok || got != ref {
		t.Fatalf("ParseDir(%q) = %v, %v", dir, got, ok)
	}
	for _, bad := range []string{"agentruns/ns/short", "other/ns/x-7f3a0c2e-7d1a-4c3b-9e7a-2a4f1f0d9c11", "agentruns/ns"} {
		if _, ok := ParseDir(bad); ok {
			t.Errorf("ParseDir(%q) accepted", bad)
		}
	}
}

func TestRunRefValidate(t *testing.T) {
	if err := (RunRef{Namespace: "ns", Name: "../x", UID: "u"}).Validate(); err == nil {
		t.Fatal("path-escaping name accepted")
	}
	if err := (RunRef{Namespace: "ns", Name: "x"}).Validate(); err == nil {
		t.Fatal("empty uid accepted")
	}
}

func TestVerdictAndExpiry(t *testing.T) {
	if Verdict(nil, 0) != StateComplete {
		t.Fatal("clean recording not complete")
	}
	if Verdict([]Gap{{}}, 0) != StateIncomplete || Verdict(nil, 1) != StateIncomplete {
		t.Fatal("gap or write failure not incomplete")
	}
	now := time.Now()
	m := Meta{LastFlush: now, TTLSeconds: 10}
	if !m.ExpiresAt().Equal(now.Add(10 * time.Second)) {
		t.Fatal("expiry is not last flush plus TTL")
	}
	if m.Terminal() {
		t.Fatal("empty state reported terminal")
	}
}

func TestHarnessConfigFromEnv(t *testing.T) {
	env := map[string]string{}
	get := func(k string) string { return env[k] }
	if _, ok, err := HarnessConfigFromEnv(get); ok || err != nil {
		t.Fatalf("no sink: ok=%v err=%v", ok, err)
	}
	env[EnvSink] = "s3"
	env[EnvRunNamespace] = "ns"
	env[EnvRunName] = "r"
	env[EnvRunUID] = "u"
	if _, _, err := HarnessConfigFromEnv(get); err == nil {
		t.Fatal("missing S3 config accepted")
	}
	env[EnvS3Endpoint] = "minio:9000"
	env[EnvS3Bucket] = "b"
	env[EnvS3AccessKeyID] = "a"
	env[EnvS3SecretAccessKey] = "s"
	env[EnvS3Prefix] = "/p"
	env[EnvTTLSeconds] = "3600"
	c, ok, err := HarnessConfigFromEnv(get)
	if !ok || err != nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if c.S3.Prefix != "p/" || c.TTL != time.Hour {
		t.Fatalf("config = %+v", c)
	}
}

func TestS3ConfigFromSecretWriterFallback(t *testing.T) {
	data := map[string][]byte{
		SecretKeyEndpoint: []byte("s3.example"), SecretKeyBucket: []byte("b"),
		SecretKeyAccessKeyID: []byte("admin"), SecretKeySecretAccessKey: []byte("adminsecret"),
	}
	c, err := S3ConfigFromSecret(data, true)
	if err != nil || c.AccessKeyID != "admin" {
		t.Fatalf("fallback = %+v, %v", c, err)
	}
	data[SecretKeyWriterAccessKeyID] = []byte("writer")
	data[SecretKeyWriterSecretAccessKey] = []byte("writersecret")
	c, _ = S3ConfigFromSecret(data, true)
	if c.AccessKeyID != "writer" {
		t.Fatalf("writer credential not preferred: %+v", c)
	}
	c, _ = S3ConfigFromSecret(data, false)
	if c.AccessKeyID != "admin" {
		t.Fatalf("controller credential = %+v", c)
	}
}

func TestHubConfig(t *testing.T) {
	const hubURL, writerToken = "http://hub:8080", "writer"
	// The controller's own token never reaches a run: the writer config
	// carries only the optional writer token.
	data := map[string][]byte{SecretKeyEndpoint: []byte(hubURL + "/"), SecretKeyToken: []byte("ctl")}
	if c, err := HubConfigFromSecret(data, false); err != nil || c.URL != hubURL || c.Token != "ctl" {
		t.Fatalf("controller config = %+v, %v", c, err)
	}
	if c, err := HubConfigFromSecret(data, true); err != nil || c.Token != "" {
		t.Fatalf("writer config = %+v, %v", c, err)
	}
	data[SecretKeyPrefix] = []byte("x")
	if _, err := HubConfigFromSecret(data, false); err == nil {
		t.Fatal("a prefix was accepted for the hub sink")
	}

	env := map[string]string{
		EnvSink: "hub", EnvRunNamespace: "ns", EnvRunName: "r", EnvRunUID: "0b6f0c2e-7d1a-4c3b-9e7a-2a4f1f0d9c11",
		EnvHubURL: hubURL, EnvHubToken: writerToken, EnvRunHubToken: "per-run",
	}
	c, ok, err := HarnessConfigFromEnv(func(k string) string { return env[k] })
	if !ok || err != nil || c.Hub.Token != "per-run" || c.Hub.URL != hubURL {
		t.Fatalf("harness config = %+v, %v, %v", c.Hub, ok, err)
	}
	delete(env, EnvRunHubToken)
	delete(env, EnvHubURL)
	env[EnvRunHubURL] = "http://hub-from-run"
	c, _, err = HarnessConfigFromEnv(func(k string) string { return env[k] })
	if err != nil || c.Hub.Token != writerToken || c.Hub.URL != "http://hub-from-run" {
		t.Fatalf("fallback config = %+v, %v", c.Hub, err)
	}
	delete(env, EnvHubToken)
	if _, _, err := HarnessConfigFromEnv(func(k string) string { return env[k] }); err == nil {
		t.Fatal("no token was accepted")
	}
}
