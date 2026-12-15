// Copyright 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/uptrace/opentelemetry-go-extra/otelzap"
	"go.uber.org/zap"
)

const permissionsReloadPollingInterval = 5 * time.Second

// UserProfile contains the account and permissions for a user
type UserProfile struct {
	Name        string          `json:"-"` // Friendly name from config (not serialized)
	Account     string          `json:"account"`
	Permissions jwt.Permissions `json:"permissions,omitempty"`
}

// OAuth2Entry represents an OAuth2 user configuration
type OAuth2Entry struct {
	Subject       string          `json:"subject,omitempty"`
	Azp           string          `json:"azp,omitempty"` // Authorized party (client_id), alternative to subject
	Account       string          `json:"account"`
	Permissions   jwt.Permissions `json:"permissions,omitempty"`
	RequiredScope string          `json:"required_scope,omitempty"` // Required scope in JWT (defaults to "mqtt" if empty)
}

// MTLSEntry represents an mTLS user configuration
type MTLSEntry struct {
	Identity    string          `json:"identity"`
	Account     string          `json:"account"`
	Permissions jwt.Permissions `json:"permissions,omitempty"`
}

// NKeyEntry represents an NKey user configuration
type NKeyEntry struct {
	PublicKey   string          `json:"public_key"`
	Account     string          `json:"account"`
	Permissions jwt.Permissions `json:"permissions,omitempty"`
}

// SVIDKey is the DSX workload identity that an SVID entry matches exactly
type SVIDKey struct {
	Tenant    string `json:"tenant"`
	Region    string `json:"region"`
	Service   string `json:"service"`
	Partition string `json:"partition"`
	Role      string `json:"role,omitempty"`
}

// SVIDEntry represents a DSX JWT-SVID workload configuration
type SVIDEntry struct {
	SVIDKey
	Account     string          `json:"account"`
	Permissions jwt.Permissions `json:"permissions,omitempty"`
}

// NoAuthEntry represents a no-authentication user configuration
type NoAuthEntry struct {
	Account     string          `json:"account"`
	Permissions jwt.Permissions `json:"permissions,omitempty"`
}

// PermissionsConfig contains all authentication method mappings
type PermissionsConfig struct {
	OAuth2 map[string]*OAuth2Entry `json:"oauth2,omitempty"` // name -> entry
	MTLS   map[string]*MTLSEntry   `json:"mtls,omitempty"`   // name -> entry
	NKey   map[string]*NKeyEntry   `json:"nkey,omitempty"`   // name -> entry
	SVID   map[string]*SVIDEntry   `json:"svid,omitempty"`   // name -> entry
	NoAuth *NoAuthEntry            `json:"noauth,omitempty"` // optional no-auth fallback
}

// permissionsSnapshot holds one immutable, validated permissions table set so
// reloads publish every authentication method together.
type permissionsSnapshot struct {
	oauth2 map[oauth2Key]oauth2UserProfile
	mtls   map[string]UserProfile
	nkey   map[string]UserProfile
	svid   map[SVIDKey]UserProfile
	noauth *UserProfile
}

// PermissionsManager handles loading and hot-reloading of permissions
type PermissionsManager struct {
	snapshot  atomic.Pointer[permissionsSnapshot]
	stopWatch context.CancelFunc
	watchDone chan struct{}
	logger    *otelzap.Logger
}

// oauth2Key is the lookup key for OAuth2 profiles
type oauth2Key struct {
	Subject string
	Azp     string
}

// oauth2UserProfile embeds UserProfile with OAuth2-specific required scope
type oauth2UserProfile struct {
	UserProfile
	requiredScope string
}

// NewPermissionsManager creates a new permissions manager
func NewPermissionsManager(filePath string, logger *otelzap.Logger) (*PermissionsManager, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	pm := &PermissionsManager{
		watchDone: make(chan struct{}),
		logger:    logger,
	}
	if err := pm.load(data); err != nil {
		return nil, fmt.Errorf("failed to load initial config: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	pm.stopWatch = cancel
	go pm.watch(ctx, filePath, data)

	logger.Info("Permissions manager initialized", zap.String("config_path", filePath))
	return pm, nil
}

// watch reloads the permissions file whenever its contents change. Polling
// follows the symlink swap Kubernetes uses to update a mounted ConfigMap.
func (pm *PermissionsManager) watch(ctx context.Context, filePath string, loaded []byte) {
	defer close(pm.watchDone)

	ticker := time.NewTicker(permissionsReloadPollingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		data, err := os.ReadFile(filePath)
		if err != nil {
			pm.logger.Error("Error reading config file", zap.Error(err))
			continue
		}
		if bytes.Equal(data, loaded) {
			continue
		}
		loaded = data

		pm.logger.Info("Config file changed, reloading...")
		if err := pm.load(data); err != nil {
			pm.logger.Error("Error reloading config", zap.Error(err))
			continue
		}
		pm.logger.Info("Config reloaded successfully")
	}
}

// load parses the permissions configuration and swaps in one validated snapshot.
func (pm *PermissionsManager) load(data []byte) error {
	if err := rejectDuplicateJSONKeys(data); err != nil {
		return err
	}

	var config PermissionsConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return fmt.Errorf("failed to parse config JSON: %w", err)
	}

	oauth2Lookup, err := buildOAuth2Lookup(config.OAuth2)
	if err != nil {
		return err
	}

	mtlsLookup, err := buildMTLSLookup(config.MTLS)
	if err != nil {
		return err
	}

	nkeyLookup, err := buildNKeyLookup(config.NKey)
	if err != nil {
		return err
	}

	svidLookup, err := buildSVIDLookup(config.SVID)
	if err != nil {
		return err
	}

	noauthProfile, err := buildNoAuthProfile(config.NoAuth)
	if err != nil {
		return err
	}

	// Publish every lookup table together so concurrent readers never observe
	// mixed state across authentication methods.
	pm.snapshot.Store(&permissionsSnapshot{
		oauth2: oauth2Lookup,
		mtls:   mtlsLookup,
		nkey:   nkeyLookup,
		svid:   svidLookup,
		noauth: noauthProfile,
	})

	noauthStr := "disabled"
	if noauthProfile != nil {
		noauthStr = fmt.Sprintf("enabled (account: %s)", noauthProfile.Account)
	}

	if pm.logger != nil {
		pm.logger.Info("Loaded permissions config",
			zap.Int("oauth2_count", len(oauth2Lookup)),
			zap.Int("mtls_count", len(mtlsLookup)),
			zap.Int("nkey_count", len(nkeyLookup)),
			zap.Int("svid_count", len(svidLookup)),
			zap.String("noauth", noauthStr),
		)
	}

	return nil
}

// rejectDuplicateJSONKeys rejects repeated member names in any JSON object
// before json.Unmarshal collapses them into the last value.
func rejectDuplicateJSONKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	return validateUniqueJSONKeys(dec, "")
}

func validateUniqueJSONKeys(dec *json.Decoder, path string) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("failed to parse config JSON: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return fmt.Errorf("failed to parse config JSON: %w", err)
			}
			key, ok := keyTok.(string)
			if !ok {
				return fmt.Errorf("failed to parse config JSON: expected string key")
			}
			memberPath := key
			if path != "" {
				memberPath = path + "." + key
			}
			if _, exists := seen[key]; exists {
				return fmt.Errorf("duplicate JSON key %q", memberPath)
			}
			seen[key] = struct{}{}
			if err := validateUniqueJSONKeys(dec, memberPath); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil {
			return fmt.Errorf("failed to parse config JSON: %w", err)
		}
	case '[':
		for dec.More() {
			if err := validateUniqueJSONKeys(dec, path); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil {
			return fmt.Errorf("failed to parse config JSON: %w", err)
		}
	}
	return nil
}

// buildOAuth2Lookup indexes OAuth2 entries by subject and azp. Duplicate
// identities fail the load rather than one silently winning.
func buildOAuth2Lookup(entries map[string]*OAuth2Entry) (map[oauth2Key]oauth2UserProfile, error) {
	lookup := make(map[oauth2Key]oauth2UserProfile, len(entries))
	owners := make(map[oauth2Key]string, len(entries))
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[name]
		if entry == nil {
			return nil, fmt.Errorf("OAuth2 entry '%s' is empty", name)
		}
		subject := os.ExpandEnv(entry.Subject)
		azp := os.ExpandEnv(entry.Azp)
		account := os.ExpandEnv(entry.Account)
		requiredScope := os.ExpandEnv(entry.RequiredScope)

		if subject == "" && azp == "" {
			return nil, fmt.Errorf("OAuth2 entry '%s' must have either 'subject' or 'azp' field", name)
		}
		if account == "" {
			return nil, fmt.Errorf("OAuth2 entry '%s' must set account", name)
		}
		if requiredScope == "" {
			requiredScope = "mqtt"
		}

		key := oauth2Key{
			Subject: subject,
			Azp:     azp,
		}
		if owner, ok := owners[key]; ok {
			return nil, fmt.Errorf("OAuth2 entries '%s' and '%s' match the same identity", owner, name)
		}
		owners[key] = name
		lookup[key] = oauth2UserProfile{
			UserProfile: UserProfile{
				Name:        name,
				Account:     account,
				Permissions: entry.Permissions,
			},
			requiredScope: requiredScope,
		}
	}
	return lookup, nil
}

// buildMTLSLookup indexes mTLS entries by certificate identity. Duplicate
// identities fail the load rather than one silently winning.
func buildMTLSLookup(entries map[string]*MTLSEntry) (map[string]UserProfile, error) {
	lookup := make(map[string]UserProfile, len(entries))
	owners := make(map[string]string, len(entries))
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[name]
		if entry == nil {
			return nil, fmt.Errorf("mTLS entry '%s' is empty", name)
		}
		identity := os.ExpandEnv(entry.Identity)
		account := os.ExpandEnv(entry.Account)
		if identity == "" || account == "" {
			return nil, fmt.Errorf("mTLS entry '%s' must set identity and account", name)
		}
		if owner, ok := owners[identity]; ok {
			return nil, fmt.Errorf("mTLS entries '%s' and '%s' match the same identity", owner, name)
		}
		owners[identity] = name
		lookup[identity] = UserProfile{
			Name:        name,
			Account:     account,
			Permissions: entry.Permissions,
		}
	}
	return lookup, nil
}

// buildNKeyLookup indexes NKey entries by public key. Duplicate public keys
// fail the load rather than one silently winning.
func buildNKeyLookup(entries map[string]*NKeyEntry) (map[string]UserProfile, error) {
	lookup := make(map[string]UserProfile, len(entries))
	owners := make(map[string]string, len(entries))
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[name]
		if entry == nil {
			return nil, fmt.Errorf("NKey entry '%s' is empty", name)
		}
		publicKey := os.ExpandEnv(entry.PublicKey)
		account := os.ExpandEnv(entry.Account)
		if publicKey == "" || account == "" {
			return nil, fmt.Errorf("NKey entry '%s' must set public_key and account", name)
		}
		if owner, ok := owners[publicKey]; ok {
			return nil, fmt.Errorf("NKey entries '%s' and '%s' match the same public_key", owner, name)
		}
		owners[publicKey] = name
		lookup[publicKey] = UserProfile{
			Name:        name,
			Account:     account,
			Permissions: entry.Permissions,
		}
	}
	return lookup, nil
}

func buildNoAuthProfile(entry *NoAuthEntry) (*UserProfile, error) {
	if entry == nil {
		return nil, nil
	}
	account := os.ExpandEnv(entry.Account)
	if account == "" {
		return nil, fmt.Errorf("noauth entry must set account")
	}
	return &UserProfile{
		Name:        "anonymous",
		Account:     account,
		Permissions: entry.Permissions,
	}, nil
}

// buildSVIDLookup indexes SVID entries by the identity they match. Two entries
// for the same identity fail the load rather than one silently winning.
func buildSVIDLookup(entries map[string]*SVIDEntry) (map[SVIDKey]UserProfile, error) {
	lookup := make(map[SVIDKey]UserProfile, len(entries))
	owners := make(map[SVIDKey]string, len(entries))
	// Sorted names keep the duplicate error stable across loads.
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[name]
		if entry == nil {
			return nil, fmt.Errorf("SVID entry '%s' is empty", name)
		}
		key := SVIDKey{
			Tenant:    os.ExpandEnv(entry.Tenant),
			Region:    os.ExpandEnv(entry.Region),
			Service:   os.ExpandEnv(entry.Service),
			Partition: os.ExpandEnv(entry.Partition),
			Role:      os.ExpandEnv(entry.Role),
		}
		account := os.ExpandEnv(entry.Account)
		if key.Tenant == "" || key.Region == "" || key.Service == "" || key.Partition == "" || account == "" {
			return nil, fmt.Errorf("SVID entry '%s' must set tenant, region, service, partition and account", name)
		}
		if owner, ok := owners[key]; ok {
			return nil, fmt.Errorf("SVID entries '%s' and '%s' match the same identity", owner, name)
		}
		owners[key] = name
		lookup[key] = UserProfile{
			Name:        name,
			Account:     account,
			Permissions: entry.Permissions,
		}
	}
	return lookup, nil
}

// HasOAuth2Entries reports whether the loaded permissions define any OAuth2 clients.
func (pm *PermissionsManager) HasOAuth2Entries() bool {
	snap := pm.snapshot.Load()
	return snap != nil && len(snap.oauth2) > 0
}

// GetOAuth2Profile returns the user profile and required scope for OAuth2 claims (subject and azp)
func (pm *PermissionsManager) GetOAuth2Profile(subject, azp string) (UserProfile, string, bool) {
	snap := pm.snapshot.Load()
	if snap == nil {
		return UserProfile{}, "", false
	}

	// Try exact match first (both subject and azp)
	if entry, ok := snap.oauth2[oauth2Key{Subject: subject, Azp: azp}]; ok {
		return entry.UserProfile, entry.requiredScope, true
	}

	// Try subject-only match
	if entry, ok := snap.oauth2[oauth2Key{Subject: subject}]; ok {
		return entry.UserProfile, entry.requiredScope, true
	}

	// Try azp-only match
	if entry, ok := snap.oauth2[oauth2Key{Azp: azp}]; ok {
		return entry.UserProfile, entry.requiredScope, true
	}

	return UserProfile{}, "", false
}

// GetMTLSProfile returns the user profile for an mTLS identity
func (pm *PermissionsManager) GetMTLSProfile(identity string) (UserProfile, bool) {
	snap := pm.snapshot.Load()
	if snap == nil {
		return UserProfile{}, false
	}
	profile, ok := snap.mtls[identity]
	return profile, ok
}

// GetNKeyProfile returns the user profile for an NKey public key
func (pm *PermissionsManager) GetNKeyProfile(publicKey string) (UserProfile, bool) {
	snap := pm.snapshot.Load()
	if snap == nil {
		return UserProfile{}, false
	}
	profile, ok := snap.nkey[publicKey]
	return profile, ok
}

// HasSVIDEntries reports whether the loaded permissions define any SVID entries.
func (pm *PermissionsManager) HasSVIDEntries() bool {
	snap := pm.snapshot.Load()
	return snap != nil && len(snap.svid) > 0
}

// GetSVIDProfile returns the user profile for a DSX workload identity
func (pm *PermissionsManager) GetSVIDProfile(key SVIDKey) (UserProfile, bool) {
	snap := pm.snapshot.Load()
	if snap == nil {
		return UserProfile{}, false
	}
	profile, ok := snap.svid[key]
	return profile, ok
}

// GetNoAuthProfile returns the no-auth user profile if configured
func (pm *PermissionsManager) GetNoAuthProfile() (UserProfile, bool) {
	snap := pm.snapshot.Load()
	if snap == nil || snap.noauth == nil {
		return UserProfile{}, false
	}
	return *snap.noauth, true
}

// Close stops watching the permissions file
func (pm *PermissionsManager) Close() error {
	pm.stopWatch()
	<-pm.watchDone
	return nil
}
