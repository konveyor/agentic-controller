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
	"fmt"
	"strconv"
	"strings"
	"time"
)

// SinkType names a sink implementation, as the controller's
// --recording-sink flag and the projected KONVEYOR_RECORDING_SINK carry it.
type SinkType string

const (
	// SinkNone: no sink is configured; nothing is recorded.
	SinkNone SinkType = ""
	// SinkS3: an S3-compatible object store.
	SinkS3 SinkType = "s3"
	// SinkHub: Konveyor Hub's file store, the primary integration (ADR
	// 0024 §5). Each stream is a Hub file named under agentruns/, which
	// Hub reserves for these recordings and does not reap.
	SinkHub SinkType = "hub"
)

// Environment the controller projects into a recorded run's agent
// container. Every one is controller-managed: a user copy in spec.env is
// dropped and the controller always emits the set, so a run can never
// point its writes at another run's prefix.
const (
	EnvSink         = "KONVEYOR_RECORDING_SINK"
	EnvRunNamespace = "KONVEYOR_RECORDING_RUN_NAMESPACE"
	EnvRunName      = "KONVEYOR_RECORDING_RUN_NAME"
	EnvRunUID       = "KONVEYOR_RECORDING_RUN_UID"
	EnvTTLSeconds   = "KONVEYOR_RECORDING_TTL_SECONDS"

	EnvS3Endpoint        = "KONVEYOR_RECORDING_S3_ENDPOINT"
	EnvS3Bucket          = "KONVEYOR_RECORDING_S3_BUCKET"
	EnvS3Region          = "KONVEYOR_RECORDING_S3_REGION"
	EnvS3Prefix          = "KONVEYOR_RECORDING_S3_PREFIX"
	EnvS3Insecure        = "KONVEYOR_RECORDING_S3_INSECURE"
	EnvS3AccessKeyID     = "KONVEYOR_RECORDING_S3_ACCESS_KEY_ID"
	EnvS3SecretAccessKey = "KONVEYOR_RECORDING_S3_SECRET_ACCESS_KEY"

	EnvHubURL   = "KONVEYOR_RECORDING_HUB_URL"
	EnvHubToken = "KONVEYOR_RECORDING_HUB_TOKEN"

	// EnvRunHubURL and EnvRunHubToken are the Hub endpoint and the
	// per-run Hub token that Hub injects into the runs it creates. The
	// Hub sink writes with the run's own token by preference (ADR 0024
	// §9); they are Hub's, not controller-managed.
	EnvRunHubURL   = "HUB_BASE_URL"
	EnvRunHubToken = "HUB_TOKEN"

	// EnvSkillLoaderLog is the path the skill-loader init container tees
	// its own output to, on an emptyDir the agent container also mounts,
	// so the harness can relay the completed log at startup (ADR 0024 §1).
	EnvSkillLoaderLog = "KONVEYOR_SKILL_LOADER_LOG"
)

// ManagedEnv lists every controller-managed recording variable.
var ManagedEnv = []string{
	EnvSink, EnvRunNamespace, EnvRunName, EnvRunUID, EnvTTLSeconds,
	EnvS3Endpoint, EnvS3Bucket, EnvS3Region, EnvS3Prefix, EnvS3Insecure,
	EnvS3AccessKeyID, EnvS3SecretAccessKey, EnvHubURL, EnvHubToken, EnvSkillLoaderLog,
}

// Keys of the sink Secret (--recording-sink-secret).
const (
	SecretKeyEndpoint        = "endpoint"
	SecretKeyBucket          = "bucket"
	SecretKeyRegion          = "region"
	SecretKeyPrefix          = "prefix"
	SecretKeyInsecure        = "insecure"
	SecretKeyAccessKeyID     = "accessKeyID"
	SecretKeySecretAccessKey = "secretAccessKey"
	// SecretKeyWriterAccessKeyID / SecretKeyWriterSecretAccessKey are an
	// optional, narrower credential for the harness: put/get/list only,
	// ideally scoped to the agentruns/ prefix. When absent the harness
	// receives the main credential — which, on most stores, can also
	// delete. Recommended for any shared cluster.
	SecretKeyWriterAccessKeyID     = "writerAccessKeyID"
	SecretKeyWriterSecretAccessKey = "writerSecretAccessKey"

	// SecretKeyToken is the controller's Hub token (Hub sink): a token for
	// Hub's agentic.controller service account, whose role grants files
	// get, post, patch and delete — to read, salvage into and delete
	// recordings. An admin mints it with POST /serviceaccounts/11/tokens. SecretKeyWriterToken is an optional token handed to runs
	// that Hub did not create and so carry no HUB_TOKEN of their own; the
	// controller's own token is never handed to a run.
	SecretKeyToken       = "token"
	SecretKeyWriterToken = "writerToken"
)

// HubConfig locates a Konveyor Hub and the token to use with it.
type HubConfig struct {
	URL   string
	Token string
}

// Validate reports the first missing required field.
func (c HubConfig) Validate() error {
	switch {
	case c.URL == "":
		return fmt.Errorf("hub sink: endpoint is required")
	case c.Token == "":
		return fmt.Errorf("hub sink: token is required")
	}
	return nil
}

// HubConfigFromSecret reads the controller's sink Secret for the Hub
// sink. writer selects the optional run credential, which may be empty.
func HubConfigFromSecret(data map[string][]byte, writer bool) (HubConfig, error) {
	get := func(k string) string { return strings.TrimSpace(string(data[k])) }
	if get(SecretKeyPrefix) != "" {
		// Hub exempts exactly agentruns/ from its file reaper; a prefix
		// would put recordings where Hub reaps them as orphans.
		return HubConfig{}, fmt.Errorf("hub sink: %s is not supported; Hub reserves %s/", SecretKeyPrefix, RootDir)
	}
	c := HubConfig{URL: strings.TrimRight(get(SecretKeyEndpoint), "/"), Token: get(SecretKeyToken)}
	if writer {
		c.Token = get(SecretKeyWriterToken)
		if c.URL == "" {
			return c, fmt.Errorf("hub sink: endpoint is required")
		}
		return c, nil
	}
	return c, c.Validate()
}

// S3Config locates an S3-compatible bucket and the credential for it.
type S3Config struct {
	Endpoint        string
	Bucket          string
	Region          string
	Prefix          string
	Insecure        bool
	AccessKeyID     string
	SecretAccessKey string
}

// Validate reports the first missing required field.
func (c S3Config) Validate() error {
	switch {
	case c.Endpoint == "":
		return fmt.Errorf("S3 sink: endpoint is required")
	case c.Bucket == "":
		return fmt.Errorf("S3 sink: bucket is required")
	case c.AccessKeyID == "" || c.SecretAccessKey == "":
		return fmt.Errorf("S3 sink: accessKeyID and secretAccessKey are required")
	}
	return nil
}

// S3ConfigFromSecret reads the controller's sink Secret. writer selects
// the harness credential (falling back to the main one).
func S3ConfigFromSecret(data map[string][]byte, writer bool) (S3Config, error) {
	get := func(k string) string { return strings.TrimSpace(string(data[k])) }
	c := S3Config{
		Endpoint:        get(SecretKeyEndpoint),
		Bucket:          get(SecretKeyBucket),
		Region:          get(SecretKeyRegion),
		Prefix:          NormalizePrefix(get(SecretKeyPrefix)),
		AccessKeyID:     get(SecretKeyAccessKeyID),
		SecretAccessKey: get(SecretKeySecretAccessKey),
	}
	if v := get(SecretKeyInsecure); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return S3Config{}, fmt.Errorf("S3 sink: %s: %w", SecretKeyInsecure, err)
		}
		c.Insecure = b
	}
	if writer && get(SecretKeyWriterAccessKeyID) != "" {
		c.AccessKeyID = get(SecretKeyWriterAccessKeyID)
		c.SecretAccessKey = get(SecretKeyWriterSecretAccessKey)
	}
	return c, c.Validate()
}

// HarnessConfig is everything the harness needs to record a run, as the
// controller projects it into the agent container's environment.
type HarnessConfig struct {
	Sink SinkType
	Run  RunRef
	TTL  time.Duration
	S3   S3Config
	Hub  HubConfig
	// SkillLoaderLog is the relayed init-container log, if any.
	SkillLoaderLog string
}

// HarnessConfigFromEnv reads the projected configuration. ok is false when
// no sink was projected: the run is not recorded.
func HarnessConfigFromEnv(getenv func(string) string) (HarnessConfig, bool, error) {
	sink := SinkType(strings.TrimSpace(getenv(EnvSink)))
	if sink == SinkNone {
		return HarnessConfig{}, false, nil
	}
	c := HarnessConfig{
		Sink: sink,
		Run: RunRef{
			Namespace: getenv(EnvRunNamespace),
			Name:      getenv(EnvRunName),
			UID:       getenv(EnvRunUID),
		},
		SkillLoaderLog: getenv(EnvSkillLoaderLog),
	}
	if err := c.Run.Validate(); err != nil {
		return c, true, fmt.Errorf("recording: %w", err)
	}
	if v := getenv(EnvTTLSeconds); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return c, true, fmt.Errorf("recording: %s=%q is not a non-negative integer", EnvTTLSeconds, v)
		}
		c.TTL = time.Duration(n) * time.Second
	}
	switch sink {
	case SinkS3:
		c.S3 = S3Config{
			Endpoint:        getenv(EnvS3Endpoint),
			Bucket:          getenv(EnvS3Bucket),
			Region:          getenv(EnvS3Region),
			Prefix:          NormalizePrefix(getenv(EnvS3Prefix)),
			AccessKeyID:     getenv(EnvS3AccessKeyID),
			SecretAccessKey: getenv(EnvS3SecretAccessKey),
		}
		c.S3.Insecure, _ = strconv.ParseBool(getenv(EnvS3Insecure))
		if err := c.S3.Validate(); err != nil {
			return c, true, err
		}
	case SinkHub:
		// The run's own Hub token first: minted per run and revoked when
		// it ends. The projected token is the fallback for runs Hub did
		// not create.
		c.Hub = HubConfig{URL: getenv(EnvHubURL), Token: getenv(EnvRunHubToken)}
		if c.Hub.URL == "" {
			c.Hub.URL = getenv(EnvRunHubURL)
		}
		c.Hub.URL = strings.TrimRight(c.Hub.URL, "/")
		if c.Hub.Token == "" {
			c.Hub.Token = getenv(EnvHubToken)
		}
		if err := c.Hub.Validate(); err != nil {
			return c, true, err
		}
	default:
		return c, true, fmt.Errorf("recording: sink %q is not supported by this harness", sink)
	}
	return c, true, nil
}

// NormalizePrefix trims slashes and gives a non-empty prefix exactly one
// trailing slash, so it concatenates with RunRef.Dir.
func NormalizePrefix(p string) string {
	p = strings.Trim(p, "/")
	if p == "" {
		return ""
	}
	return p + "/"
}

// TerminationKey is the key the harness reports its recording under in
// the termination message (AgentRun.status.terminationData) — the channel
// the harness already uses, since it has no Kubernetes client (ADR 0024
// §8).
const TerminationKey = "recording"

// MaxReportedGaps bounds the gaps the harness puts in its termination
// message, which the kubelet caps at 4096 bytes. GapCount carries the
// full count; meta.json carries the full list.
const MaxReportedGaps = 5

// Report is the harness's account of its recording at exit.
type Report struct {
	State      State      `json:"state"`
	SkipReason SkipReason `json:"skipReason,omitempty"`
	Gaps       []Gap      `json:"gaps,omitempty"`
	GapCount   int        `json:"gapCount,omitempty"`
	LastFlush  *time.Time `json:"lastFlush,omitempty"`
}
