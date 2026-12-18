// Copyright 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/opentelemetry-go-extra/otelzap"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestPermissionsManagerReloadsKubernetesConfigMapVolume(t *testing.T) {
	volumeDir := t.TempDir()
	permissionsFile := filepath.Join(volumeDir, "permissions.json")

	writeKubernetesConfigMapVersion(t, volumeDir, "2026_05_27_00_00_00.000000001", "APP1")

	pm, err := NewPermissionsManager(permissionsFile, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, pm.Close())
	})

	requireNoAuthAccount(t, pm, "APP1")

	writeKubernetesConfigMapVersion(t, volumeDir, "2026_05_27_00_00_01.000000002", "APP2")

	require.Eventually(t, func() bool {
		profile, ok := pm.GetNoAuthProfile()
		return ok && profile.Account == "APP2"
	}, 2*permissionsReloadPollingInterval, 100*time.Millisecond)
}

func TestPermissionsManagerReloadsRewrittenFile(t *testing.T) {
	permissionsFile := filepath.Join(t.TempDir(), "permissions.json")
	writeNoAuthPermissions(t, permissionsFile, "APP1")

	pm, err := NewPermissionsManager(permissionsFile, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, pm.Close())
	})

	requireNoAuthAccount(t, pm, "APP1")

	writeNoAuthPermissions(t, permissionsFile, "APP2")

	require.Eventually(t, func() bool {
		profile, ok := pm.GetNoAuthProfile()
		return ok && profile.Account == "APP2"
	}, 2*permissionsReloadPollingInterval, 100*time.Millisecond)
}

func TestPermissionsManagerHasOAuth2Entries(t *testing.T) {
	tests := []struct {
		name   string
		config PermissionsConfig
		want   bool
	}{
		{"no entries", PermissionsConfig{NoAuth: &NoAuthEntry{Account: "APP"}}, false},
		{
			"oauth2 client",
			PermissionsConfig{OAuth2: map[string]*OAuth2Entry{"app": {Azp: "app-client", Account: "APP"}}},
			true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			data, err := json.Marshal(test.config)
			require.NoError(t, err)
			permissionsFile := filepath.Join(t.TempDir(), "permissions.json")
			require.NoError(t, os.WriteFile(permissionsFile, data, 0o600))

			pm, err := NewPermissionsManager(permissionsFile, testLogger())
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, pm.Close())
			})

			require.Equal(t, test.want, pm.HasOAuth2Entries())
		})
	}
}

func TestPermissionsManagerLoadsSVIDEntries(t *testing.T) {
	t.Setenv("TEST_SVID_REGION", "region-1")

	pm := newSVIDPermissionsManager(t, map[string]*SVIDEntry{
		"role-rule": {
			SVIDKey:     SVIDKey{Tenant: "tenant-1", Region: "${TEST_SVID_REGION}", Service: "dsx", Partition: "example.com", Role: "svid-test"},
			Account:     "CSC",
			Permissions: jwt.Permissions{Pub: jwt.Permission{Allow: []string{"svid.test.>"}}},
		},
		"service-rule": {
			SVIDKey: SVIDKey{Tenant: "tenant-1", Region: "region-1", Service: "dsx", Partition: "example.com"},
			Account: "CSC",
			Permissions: jwt.Permissions{
				Pub: jwt.Permission{Deny: []string{"svid.secret.>"}},
				Sub: jwt.Permission{Allow: []string{"svid.any.>"}},
			},
		},
	})
	require.True(t, pm.HasSVIDEntries())

	dsx := SVIDKey{Tenant: "tenant-1", Region: "region-1", Service: "dsx", Partition: "example.com"}
	withRole := func(role string) SVIDKey {
		key := dsx
		key.Role = role
		return key
	}

	tests := []struct {
		name     string
		key      SVIDKey
		wantRule string
		wantPub  jwt.Permission
		wantSub  jwt.Permission
	}{
		{
			name:     "role rule",
			key:      withRole("svid-test"),
			wantRule: "role-rule",
			wantPub:  jwt.Permission{Allow: []string{"svid.test.>"}},
		},
		{
			name:     "rule without a role",
			key:      dsx,
			wantRule: "service-rule",
			wantPub:  jwt.Permission{Deny: []string{"svid.secret.>"}},
			wantSub:  jwt.Permission{Allow: []string{"svid.any.>"}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			profile, ok := pm.GetSVIDProfile(test.key)
			require.True(t, ok)
			assert.Equal(t, test.wantRule, profile.Name)
			assert.Equal(t, "CSC", profile.Account)
			assert.Equal(t, test.wantPub, profile.Permissions.Pub)
			assert.Equal(t, test.wantSub, profile.Permissions.Sub)
		})
	}

	t.Run("other role has no rule", func(t *testing.T) {
		_, ok := pm.GetSVIDProfile(withRole("other"))
		assert.False(t, ok)
	})

	t.Run("other service has no rule", func(t *testing.T) {
		key := withRole("svid-test")
		key.Service = "other"
		_, ok := pm.GetSVIDProfile(key)
		assert.False(t, ok)
	})
}

// The identity fields of an svid entry sit next to account in the JSON, and
// each of them expands ${VAR}.
func TestPermissionsManagerReadsFlatSVIDEntryJSON(t *testing.T) {
	t.Setenv("TEST_SVID_TENANT", "tenant-1")
	t.Setenv("TEST_SVID_REGION", "region-1")
	t.Setenv("TEST_SVID_SERVICE", "dsx")
	t.Setenv("TEST_SVID_PARTITION", "example.com")
	t.Setenv("TEST_SVID_ROLE", "svid-test")

	path := filepath.Join(t.TempDir(), "permissions.json")
	require.NoError(t, os.WriteFile(path, []byte(`{
  "svid": {
    "rule": {
      "tenant": "${TEST_SVID_TENANT}",
      "region": "${TEST_SVID_REGION}",
      "service": "${TEST_SVID_SERVICE}",
      "partition": "${TEST_SVID_PARTITION}",
      "role": "${TEST_SVID_ROLE}",
      "account": "CSC",
      "permissions": {"pub": {"allow": ["svid.test.>"]}}
    }
  }
}`), 0o600))
	pm, err := NewPermissionsManager(path, testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pm.Close()) })

	key := SVIDKey{Tenant: "tenant-1", Region: "region-1", Service: "dsx", Partition: "example.com", Role: "svid-test"}
	profile, ok := pm.GetSVIDProfile(key)
	require.True(t, ok)
	assert.Equal(t, "rule", profile.Name)
	assert.Equal(t, jwt.Permission{Allow: []string{"svid.test.>"}}, profile.Permissions.Pub)

	key.Role = "other"
	_, ok = pm.GetSVIDProfile(key)
	assert.False(t, ok, "the rule must keep its role")
}

func TestPermissionsManagerGetProfilesBeforeLoad(t *testing.T) {
	pm := &PermissionsManager{}

	assert.False(t, pm.HasOAuth2Entries())
	assert.False(t, pm.HasSVIDEntries())

	oauthProfile, scope, ok := pm.GetOAuth2Profile("user@example.com", "client")
	assert.False(t, ok)
	assert.Empty(t, scope)
	assert.Equal(t, UserProfile{}, oauthProfile)

	mtlsProfile, ok := pm.GetMTLSProfile("CN=device1")
	assert.False(t, ok)
	assert.Equal(t, UserProfile{}, mtlsProfile)

	nkeyProfile, ok := pm.GetNKeyProfile("UDUMMYKEY")
	assert.False(t, ok)
	assert.Equal(t, UserProfile{}, nkeyProfile)

	noauthProfile, ok := pm.GetNoAuthProfile()
	assert.False(t, ok)
	assert.Equal(t, UserProfile{}, noauthProfile)
}

func TestPermissionsManagerRejectsInvalidEntries(t *testing.T) {
	tests := []struct {
		name      string
		unsetEnv  string
		config    PermissionsConfig
		wantError string
	}{
		{
			name:      "oauth2 null entry",
			config:    PermissionsConfig{OAuth2: map[string]*OAuth2Entry{"null": nil}},
			wantError: "OAuth2 entry 'null' is empty",
		},
		{
			name:      "oauth2 missing subject and azp",
			config:    PermissionsConfig{OAuth2: map[string]*OAuth2Entry{"empty-id": {Account: "CSC"}}},
			wantError: "OAuth2 entry 'empty-id' must have either 'subject' or 'azp' field",
		},
		{
			name:      "oauth2 missing account",
			config:    PermissionsConfig{OAuth2: map[string]*OAuth2Entry{"no-account": {Azp: "client"}}},
			wantError: "OAuth2 entry 'no-account' must set account",
		},
		{
			name:      "oauth2 unset account variable",
			unsetEnv:  "TEST_OAUTH2_UNSET",
			config:    PermissionsConfig{OAuth2: map[string]*OAuth2Entry{"unset": {Azp: "client", Account: "${TEST_OAUTH2_UNSET}"}}},
			wantError: "OAuth2 entry 'unset' must set account",
		},
		{
			name: "oauth2 duplicate subject",
			config: PermissionsConfig{OAuth2: map[string]*OAuth2Entry{
				"first":  {Subject: "user@example.com", Account: "CSC"},
				"second": {Subject: "user@example.com", Account: "APP"},
			}},
			wantError: "OAuth2 entries 'first' and 'second' match the same identity",
		},
		{
			name: "oauth2 duplicate azp",
			config: PermissionsConfig{OAuth2: map[string]*OAuth2Entry{
				"first":  {Azp: "mqtt-client", Account: "CSC"},
				"second": {Azp: "mqtt-client", Account: "APP"},
			}},
			wantError: "OAuth2 entries 'first' and 'second' match the same identity",
		},
		{
			name:      "mtls null entry",
			config:    PermissionsConfig{MTLS: map[string]*MTLSEntry{"null": nil}},
			wantError: "mTLS entry 'null' is empty",
		},
		{
			name:      "mtls missing identity",
			config:    PermissionsConfig{MTLS: map[string]*MTLSEntry{"no-id": {Account: "CSC"}}},
			wantError: "mTLS entry 'no-id' must set identity and account",
		},
		{
			name:      "mtls missing account",
			config:    PermissionsConfig{MTLS: map[string]*MTLSEntry{"no-account": {Identity: "CN=device1"}}},
			wantError: "mTLS entry 'no-account' must set identity and account",
		},
		{
			name:      "mtls unset identity variable",
			unsetEnv:  "TEST_MTLS_UNSET",
			config:    PermissionsConfig{MTLS: map[string]*MTLSEntry{"unset": {Identity: "${TEST_MTLS_UNSET}", Account: "CSC"}}},
			wantError: "mTLS entry 'unset' must set identity and account",
		},
		{
			name: "mtls duplicate identity",
			config: PermissionsConfig{MTLS: map[string]*MTLSEntry{
				"first":  {Identity: "CN=device1", Account: "CSC"},
				"second": {Identity: "CN=device1", Account: "APP"},
			}},
			wantError: "mTLS entries 'first' and 'second' match the same identity",
		},
		{
			name:      "nkey null entry",
			config:    PermissionsConfig{NKey: map[string]*NKeyEntry{"null": nil}},
			wantError: "NKey entry 'null' is empty",
		},
		{
			name:      "nkey missing public_key",
			config:    PermissionsConfig{NKey: map[string]*NKeyEntry{"no-key": {Account: "CSC"}}},
			wantError: "NKey entry 'no-key' must set public_key and account",
		},
		{
			name:      "nkey missing account",
			config:    PermissionsConfig{NKey: map[string]*NKeyEntry{"no-account": {PublicKey: "UPUBKEY"}}},
			wantError: "NKey entry 'no-account' must set public_key and account",
		},
		{
			name:      "nkey unset public_key variable",
			unsetEnv:  "TEST_NKEY_UNSET",
			config:    PermissionsConfig{NKey: map[string]*NKeyEntry{"unset": {PublicKey: "${TEST_NKEY_UNSET}", Account: "CSC"}}},
			wantError: "NKey entry 'unset' must set public_key and account",
		},
		{
			name: "nkey duplicate public_key",
			config: PermissionsConfig{NKey: map[string]*NKeyEntry{
				"first":  {PublicKey: "UPUBKEY", Account: "CSC"},
				"second": {PublicKey: "UPUBKEY", Account: "APP"},
			}},
			wantError: "NKey entries 'first' and 'second' match the same public_key",
		},
		{
			name:      "noauth missing account",
			config:    PermissionsConfig{NoAuth: &NoAuthEntry{}},
			wantError: "noauth entry must set account",
		},
		{
			name:      "noauth unset account variable",
			unsetEnv:  "TEST_NOAUTH_UNSET",
			config:    PermissionsConfig{NoAuth: &NoAuthEntry{Account: "${TEST_NOAUTH_UNSET}"}},
			wantError: "noauth entry must set account",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.unsetEnv != "" {
				// Record the original value for restoration, then remove it for this subtest.
				t.Setenv(test.unsetEnv, "")
				require.NoError(t, os.Unsetenv(test.unsetEnv))
			}
			data, err := json.Marshal(test.config)
			require.NoError(t, err)

			pm := &PermissionsManager{logger: testLogger()}
			err = pm.load(data)
			require.ErrorContains(t, err, test.wantError)
		})
	}
}

func TestPermissionsManagerRejectsDuplicateJSONKeys(t *testing.T) {
	tests := []struct {
		name      string
		rawJSON   string
		wantError string
	}{
		{
			name:      "repeated oauth2 entry name shadows null entry",
			rawJSON:   `{"oauth2":{"app":null,"app":{"azp":"client","account":"APP2"}}}`,
			wantError: `duplicate JSON key "oauth2.app"`,
		},
		{
			name:      "repeated mtls entry name",
			rawJSON:   `{"mtls":{"dev":{"identity":"CN=a","account":"APP1"},"dev":{"identity":"CN=b","account":"APP2"}}}`,
			wantError: `duplicate JSON key "mtls.dev"`,
		},
		{
			name:      "repeated nkey entry name",
			rawJSON:   `{"nkey":{"svc":{"public_key":"U1","account":"APP1"},"svc":{"public_key":"U2","account":"APP2"}}}`,
			wantError: `duplicate JSON key "nkey.svc"`,
		},
		{
			name:      "repeated svid entry name",
			rawJSON:   `{"svid":{"rule":null,"rule":{"tenant":"t","region":"r","service":"s","partition":"p","account":"CSC"}}}`,
			wantError: `duplicate JSON key "svid.rule"`,
		},
		{
			name:      "repeated top-level section",
			rawJSON:   `{"oauth2":{"a":{"azp":"c1","account":"APP1"}},"oauth2":{"b":{"azp":"c2","account":"APP2"}}}`,
			wantError: `duplicate JSON key "oauth2"`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pm := &PermissionsManager{logger: testLogger()}
			err := pm.load([]byte(test.rawJSON))
			require.ErrorContains(t, err, test.wantError)
		})
	}

	t.Run("unique entry name loads normally", func(t *testing.T) {
		pm := &PermissionsManager{logger: testLogger()}
		err := pm.load([]byte(`{"oauth2":{"app":{"azp":"client","account":"APP2","permissions":{"pub":{"allow":["a.>"]}}}}}`))
		require.NoError(t, err)
		profile, _, ok := pm.GetOAuth2Profile("", "client")
		require.True(t, ok)
		assert.Equal(t, "APP2", profile.Account)
	})
}

func TestPermissionsManagerKeepsSnapshotWhenReloadFails(t *testing.T) {
	svidKey := SVIDKey{Tenant: "tenant-1", Region: "region-1", Service: "dsx", Partition: "example.com"}
	valid, err := json.Marshal(PermissionsConfig{
		OAuth2: map[string]*OAuth2Entry{"oauth": {Azp: "client", Account: "APP1"}},
		MTLS:   map[string]*MTLSEntry{"mtls": {Identity: "CN=device1", Account: "APP1"}},
		NKey:   map[string]*NKeyEntry{"nkey": {PublicKey: "UPUBKEY1", Account: "APP1"}},
		SVID:   map[string]*SVIDEntry{"svid": {SVIDKey: svidKey, Account: "APP1"}},
		NoAuth: &NoAuthEntry{Account: "APP1"},
	})
	require.NoError(t, err)

	pm := &PermissionsManager{logger: testLogger()}
	require.NoError(t, pm.load(valid))

	// A reload that fails on the final section must leave every earlier section intact.
	invalid, err := json.Marshal(PermissionsConfig{
		OAuth2: map[string]*OAuth2Entry{"oauth": {Azp: "client", Account: "APP2"}},
		MTLS:   map[string]*MTLSEntry{"mtls": {Identity: "CN=device1", Account: "APP2"}},
		NKey:   map[string]*NKeyEntry{"nkey": {PublicKey: "UPUBKEY1", Account: "APP2"}},
		SVID:   map[string]*SVIDEntry{"svid": {SVIDKey: svidKey, Account: "APP2"}},
		NoAuth: &NoAuthEntry{},
	})
	require.NoError(t, err)
	require.ErrorContains(t, pm.load(invalid), "noauth entry must set account")

	oauthProfile, _, ok := pm.GetOAuth2Profile("", "client")
	require.True(t, ok)
	assert.Equal(t, "APP1", oauthProfile.Account)

	mtlsProfile, ok := pm.GetMTLSProfile("CN=device1")
	require.True(t, ok)
	assert.Equal(t, "APP1", mtlsProfile.Account)

	nkeyProfile, ok := pm.GetNKeyProfile("UPUBKEY1")
	require.True(t, ok)
	assert.Equal(t, "APP1", nkeyProfile.Account)

	svidProfile, ok := pm.GetSVIDProfile(svidKey)
	require.True(t, ok)
	assert.Equal(t, "APP1", svidProfile.Account)

	requireNoAuthAccount(t, pm, "APP1")
}

func TestPermissionsManagerAtomicSnapshotReload(t *testing.T) {
	svidKey := SVIDKey{Tenant: "tenant-1", Region: "region-1", Service: "dsx", Partition: "example.com"}
	marshalVersion := func(account string) []byte {
		t.Helper()
		data, err := json.Marshal(PermissionsConfig{
			OAuth2: map[string]*OAuth2Entry{"oauth": {Azp: "client", Account: account}},
			MTLS:   map[string]*MTLSEntry{"mtls": {Identity: "CN=device1", Account: account}},
			NKey:   map[string]*NKeyEntry{"nkey": {PublicKey: "UPUBKEY1", Account: account}},
			SVID:   map[string]*SVIDEntry{"svid": {SVIDKey: svidKey, Account: account}},
			NoAuth: &NoAuthEntry{Account: account},
		})
		require.NoError(t, err)
		return data
	}
	assertSnapshotAccount := func(t *testing.T, snap *permissionsSnapshot, want string) {
		t.Helper()
		if !assert.NotNil(t, snap) || !assert.NotNil(t, snap.noauth) {
			return
		}
		assert.Equal(t, want, snap.noauth.Account)
		assert.Equal(t, want, snap.oauth2[oauth2Key{Azp: "client"}].Account)
		assert.Equal(t, want, snap.mtls["CN=device1"].Account)
		assert.Equal(t, want, snap.nkey["UPUBKEY1"].Account)
		assert.Equal(t, want, snap.svid[svidKey].Account)
	}

	v1 := marshalVersion("APP1")
	v2 := marshalVersion("APP2")

	pm := &PermissionsManager{logger: testLogger()}
	require.NoError(t, pm.load(v1))

	// A previously held snapshot must stay immutable after a newer snapshot loads.
	retainedV1 := pm.snapshot.Load()
	require.NoError(t, pm.load(v2))
	publishedV2 := pm.snapshot.Load()
	assert.NotSame(t, retainedV1, publishedV2)
	assertSnapshotAccount(t, retainedV1, "APP1")
	assertSnapshotAccount(t, publishedV2, "APP2")

	// Synchronize the initial reload back to APP1 and then to APP2 so the reader
	// must observe both versions before racing through repeated swaps.
	require.NoError(t, pm.load(v1))

	const iterations = 200
	sawV1 := make(chan struct{})
	loadedV2 := make(chan struct{})
	sawV2 := make(chan struct{})
	writerDone := make(chan struct{})
	var sawAPP1, sawAPP2 bool

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		defer close(writerDone)
		<-sawV1
		assert.NoError(t, pm.load(v2))
		close(loadedV2)
		<-sawV2
		for i := range iterations {
			if i%2 == 0 {
				assert.NoError(t, pm.load(v1))
			} else {
				assert.NoError(t, pm.load(v2))
			}
		}
	}()

	go func() {
		defer wg.Done()
		assertSnapshotAccount(t, pm.snapshot.Load(), "APP1")
		sawAPP1 = true
		close(sawV1)

		<-loadedV2
		assertSnapshotAccount(t, pm.snapshot.Load(), "APP2")
		sawAPP2 = true
		close(sawV2)

		for {
			snap := pm.snapshot.Load()
			if !assert.NotNil(t, snap) || !assert.NotNil(t, snap.noauth) {
				return
			}
			account := snap.noauth.Account
			assertSnapshotAccount(t, snap, account)
			select {
			case <-writerDone:
				return
			default:
			}
		}
	}()

	wg.Wait()
	assert.True(t, sawAPP1)
	assert.True(t, sawAPP2)
}

func TestPermissionsManagerGetSVIDProfileBeforeLoad(t *testing.T) {
	pm := &PermissionsManager{}

	for _, role := range []string{"svid-test", ""} {
		key := SVIDKey{Tenant: "tenant-1", Region: "region-1", Service: "dsx", Partition: "example.com", Role: role}
		profile, ok := pm.GetSVIDProfile(key)
		assert.False(t, ok, "role %q", role)
		assert.Equal(t, UserProfile{}, profile, "role %q", role)
	}
}

func TestPermissionsManagerRejectsInvalidSVIDEntries(t *testing.T) {
	entry := func(role string) *SVIDEntry {
		return &SVIDEntry{
			SVIDKey: SVIDKey{Tenant: "tenant-1", Region: "region-1", Service: "dsx", Partition: "example.com", Role: role},
			Account: "CSC",
		}
	}

	tests := []struct {
		name      string
		entries   map[string]*SVIDEntry
		wantError string
	}{
		{
			name:      "duplicate identity",
			entries:   map[string]*SVIDEntry{"first": entry("svid-test"), "second": entry("svid-test")},
			wantError: "SVID entries 'first' and 'second' match the same identity",
		},
		{
			name:      "duplicate service-wide identity",
			entries:   map[string]*SVIDEntry{"first": entry(""), "second": entry("")},
			wantError: "SVID entries 'first' and 'second' match the same identity",
		},
		{
			name:      "missing partition",
			entries:   map[string]*SVIDEntry{"no-partition": {SVIDKey: SVIDKey{Tenant: "tenant-1", Region: "region-1", Service: "dsx"}, Account: "CSC"}},
			wantError: "SVID entry 'no-partition' must set tenant, region, service, partition and account",
		},
		{
			name:      "missing account",
			entries:   map[string]*SVIDEntry{"no-account": {SVIDKey: SVIDKey{Tenant: "tenant-1", Region: "region-1", Service: "dsx", Partition: "example.com"}}},
			wantError: "SVID entry 'no-account' must set tenant, region, service, partition and account",
		},
		{
			name:      "unset variable",
			entries:   map[string]*SVIDEntry{"unset": {SVIDKey: SVIDKey{Tenant: "${TEST_SVID_UNSET}", Region: "region-1", Service: "dsx", Partition: "example.com"}, Account: "CSC"}},
			wantError: "SVID entry 'unset' must set tenant",
		},
		{
			name:      "null entry",
			entries:   map[string]*SVIDEntry{"null": nil},
			wantError: "SVID entry 'null' is empty",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := NewPermissionsManager(writeSVIDPermissions(t, test.entries), testLogger())
			require.ErrorContains(t, err, test.wantError)
		})
	}
}

func TestPermissionsManagerKeepsSVIDRulesWhenReloadFails(t *testing.T) {
	rule := &SVIDEntry{SVIDKey: SVIDKey{Tenant: "tenant-1", Region: "region-1", Service: "dsx", Partition: "example.com"}, Account: "CSC"}
	path := writeSVIDPermissions(t, map[string]*SVIDEntry{"rule": rule})
	core, logs := observer.New(zap.ErrorLevel)
	pm, err := NewPermissionsManager(path, otelzap.New(zap.New(core)))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pm.Close()) })

	data, err := json.Marshal(PermissionsConfig{SVID: map[string]*SVIDEntry{"a": rule, "b": rule}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	require.Eventually(t, func() bool {
		return logs.FilterMessage("Error reloading config").Len() > 0
	}, 2*permissionsReloadPollingInterval, 100*time.Millisecond)
	assert.Contains(t, logs.All()[0].ContextMap()["error"], "match the same identity")

	profile, ok := pm.GetSVIDProfile(SVIDKey{Tenant: "tenant-1", Region: "region-1", Service: "dsx", Partition: "example.com"})
	require.True(t, ok)
	assert.Equal(t, "rule", profile.Name)
}

func newSVIDPermissionsManager(t *testing.T, entries map[string]*SVIDEntry) *PermissionsManager {
	t.Helper()

	pm, err := NewPermissionsManager(writeSVIDPermissions(t, entries), testLogger())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pm.Close()) })
	return pm
}

func writeSVIDPermissions(t *testing.T, entries map[string]*SVIDEntry) string {
	t.Helper()

	data, err := json.Marshal(PermissionsConfig{SVID: entries})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "permissions.json")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

func testLogger() *otelzap.Logger {
	return otelzap.New(zap.NewNop())
}

func writeKubernetesConfigMapVersion(t *testing.T, volumeDir, version, account string) {
	t.Helper()

	versionName := ".." + version
	versionDir := filepath.Join(volumeDir, versionName)
	require.NoError(t, os.Mkdir(versionDir, 0o755))
	writeNoAuthPermissions(t, filepath.Join(versionDir, "permissions.json"), account)

	tmpLink := filepath.Join(volumeDir, "..data_tmp")
	require.NoError(t, os.RemoveAll(tmpLink))
	require.NoError(t, os.Symlink(versionName, tmpLink))
	require.NoError(t, os.Rename(tmpLink, filepath.Join(volumeDir, "..data")))

	permissionsLink := filepath.Join(volumeDir, "permissions.json")
	if _, err := os.Lstat(permissionsLink); os.IsNotExist(err) {
		require.NoError(t, os.Symlink(filepath.Join("..data", "permissions.json"), permissionsLink))
	} else {
		require.NoError(t, err)
	}
}

func writeNoAuthPermissions(t *testing.T, path, account string) {
	t.Helper()

	data, err := json.Marshal(PermissionsConfig{
		NoAuth: &NoAuthEntry{
			Account: account,
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o644))
}

func requireNoAuthAccount(t *testing.T, pm *PermissionsManager, account string) {
	t.Helper()

	profile, ok := pm.GetNoAuthProfile()
	require.True(t, ok)
	require.Equal(t, account, profile.Account)
}
