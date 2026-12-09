// Copyright 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"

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
	MaxSubs     int64           `json:"max_subs,omitempty"`
	MaxData     int64           `json:"max_data,omitempty"`
	MaxPayload  int64           `json:"max_payload,omitempty"`
}

// OAuth2Entry represents an OAuth2 user configuration
type OAuth2Entry struct {
	Subject       string          `json:"subject,omitempty"`
	Azp           string          `json:"azp,omitempty"` // Authorized party (client_id), alternative to subject
	Account       string          `json:"account"`
	Permissions   jwt.Permissions `json:"permissions,omitempty"`
	RequiredScope string          `json:"required_scope,omitempty"` // Required scope in JWT (defaults to "mqtt" if empty)
	MaxSubs       int64           `json:"max_subs,omitempty"`
	MaxData       int64           `json:"max_data,omitempty"`
	MaxPayload    int64           `json:"max_payload,omitempty"`
}

// MTLSEntry represents an mTLS user configuration
type MTLSEntry struct {
	Identity    string          `json:"identity"`
	Account     string          `json:"account"`
	Permissions jwt.Permissions `json:"permissions,omitempty"`
	MaxSubs     int64           `json:"max_subs,omitempty"`
	MaxData     int64           `json:"max_data,omitempty"`
	MaxPayload  int64           `json:"max_payload,omitempty"`
}

// NKeyEntry represents an NKey user configuration
type NKeyEntry struct {
	PublicKey   string          `json:"public_key"`
	Account     string          `json:"account"`
	Permissions jwt.Permissions `json:"permissions,omitempty"`
	MaxSubs     int64           `json:"max_subs,omitempty"`
	MaxData     int64           `json:"max_data,omitempty"`
	MaxPayload  int64           `json:"max_payload,omitempty"`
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
	MaxSubs     int64           `json:"max_subs,omitempty"`
	MaxData     int64           `json:"max_data,omitempty"`
	MaxPayload  int64           `json:"max_payload,omitempty"`
}

// NoAuthEntry represents a no-authentication user configuration
type NoAuthEntry struct {
	Account     string          `json:"account"`
	Permissions jwt.Permissions `json:"permissions,omitempty"`
	MaxSubs     int64           `json:"max_subs,omitempty"`
	MaxData     int64           `json:"max_data,omitempty"`
	MaxPayload  int64           `json:"max_payload,omitempty"`
}

// PermissionsConfig contains all authentication method mappings
type PermissionsConfig struct {
	OAuth2 map[string]*OAuth2Entry `json:"oauth2,omitempty"` // name -> entry
	MTLS   map[string]*MTLSEntry   `json:"mtls,omitempty"`   // name -> entry
	NKey   map[string]*NKeyEntry   `json:"nkey,omitempty"`   // name -> entry
	SVID   map[string]*SVIDEntry   `json:"svid,omitempty"`   // name -> entry
	NoAuth *NoAuthEntry            `json:"noauth,omitempty"` // optional no-auth fallback
}

// PermissionsManager handles loading and hot-reloading of permissions
type PermissionsManager struct {
	oauth2Lookup  atomic.Pointer[map[oauth2Key]oauth2UserProfile] // key -> profile with scope
	mtlsLookup    atomic.Pointer[map[string]UserProfile]          // identity -> profile
	nkeyLookup    atomic.Pointer[map[string]UserProfile]          // public_key -> profile
	svidLookup    atomic.Pointer[map[SVIDKey]UserProfile]         // DSX identity -> profile
	noauthProfile atomic.Pointer[UserProfile]                     // optional no-auth profile
	stopWatch     context.CancelFunc
	watchDone     chan struct{}
	logger        *otelzap.Logger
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

// load parses the permissions configuration and swaps in its lookups
func safeExpandEnv(s string) string {
	return os.Expand(s, func(v string) string {
		vLower := strings.ToLower(v)
		if strings.Contains(vLower, "secret") ||
			strings.Contains(vLower, "seed") ||
			strings.Contains(vLower, "token") ||
			strings.Contains(vLower, "password") ||
			strings.Contains(vLower, "key") {
			return ""
		}
		return os.Getenv(v)
	})
}

func (pm *PermissionsManager) load(data []byte) error {
	var config PermissionsConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return fmt.Errorf("failed to parse config JSON: %w", err)
	}

	// Build lookup maps for O(1) access
	// Expand env vars on string values (not keys) using safeExpandEnv
	oauth2Lookup := make(map[oauth2Key]oauth2UserProfile)
	for name, entry := range config.OAuth2 {
		subject := safeExpandEnv(entry.Subject)
		azp := safeExpandEnv(entry.Azp)
		account := safeExpandEnv(entry.Account)
		requiredScope := safeExpandEnv(entry.RequiredScope)

		if subject == "" && azp == "" {
			return fmt.Errorf("OAuth2 entry '%s' must have either 'subject' or 'azp' field", name)
		}
		if requiredScope == "" {
			requiredScope = "mqtt"
		}

		key := oauth2Key{
			Subject: subject,
			Azp:     azp,
		}
		oauth2Lookup[key] = oauth2UserProfile{
			UserProfile: UserProfile{
				Name:        name,
				Account:     account,
				Permissions: entry.Permissions,
				MaxSubs:     entry.MaxSubs,
				MaxData:     entry.MaxData,
				MaxPayload:  entry.MaxPayload,
			},
			requiredScope: requiredScope,
		}
	}

	mtlsLookup := make(map[string]UserProfile)
	for name, entry := range config.MTLS {
		identity := safeExpandEnv(entry.Identity)
		account := safeExpandEnv(entry.Account)
		mtlsLookup[identity] = UserProfile{
			Name:        name,
			Account:     account,
			Permissions: entry.Permissions,
			MaxSubs:     entry.MaxSubs,
			MaxData:     entry.MaxData,
			MaxPayload:  entry.MaxPayload,
		}
	}

	nkeyLookup := make(map[string]UserProfile)
	for name, entry := range config.NKey {
		publicKey := safeExpandEnv(entry.PublicKey)
		account := safeExpandEnv(entry.Account)
		nkeyLookup[publicKey] = UserProfile{
			Name:        name,
			Account:     account,
			Permissions: entry.Permissions,
			MaxSubs:     entry.MaxSubs,
			MaxData:     entry.MaxData,
			MaxPayload:  entry.MaxPayload,
		}
	}

	svidLookup, err := buildSVIDLookup(config.SVID)
	if err != nil {
		return err
	}

	if config.NoAuth != nil {
		account := safeExpandEnv(config.NoAuth.Account)
		noauthProfile := UserProfile{
			Name:        "anonymous",
			Account:     account,
			Permissions: config.NoAuth.Permissions,
			MaxSubs:     config.NoAuth.MaxSubs,
			MaxData:     config.NoAuth.MaxData,
			MaxPayload:  config.NoAuth.MaxPayload,
		}
		pm.noauthProfile.Store(&noauthProfile)
	} else {
		pm.noauthProfile.Store(nil)
	}

	// Atomic swaps
	pm.oauth2Lookup.Store(&oauth2Lookup)
	pm.mtlsLookup.Store(&mtlsLookup)
	pm.nkeyLookup.Store(&nkeyLookup)
	pm.svidLookup.Store(&svidLookup)

	noauthStr := "disabled"
	if config.NoAuth != nil {
		noauthStr = fmt.Sprintf("enabled (account: %s)", config.NoAuth.Account)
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
			Tenant:    safeExpandEnv(entry.Tenant),
			Region:    safeExpandEnv(entry.Region),
			Service:   safeExpandEnv(entry.Service),
			Partition: safeExpandEnv(entry.Partition),
			Role:      safeExpandEnv(entry.Role),
		}
		account := safeExpandEnv(entry.Account)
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
			MaxSubs:     entry.MaxSubs,
			MaxData:     entry.MaxData,
			MaxPayload:  entry.MaxPayload,
		}
	}
	return lookup, nil
}

// HasOAuth2Entries reports whether the loaded permissions define any OAuth2 clients.
func (pm *PermissionsManager) HasOAuth2Entries() bool {
	lookup := pm.oauth2Lookup.Load()
	return lookup != nil && len(*lookup) > 0
}

// GetOAuth2Profile returns the user profile and required scope for OAuth2 claims (subject and azp)
func (pm *PermissionsManager) GetOAuth2Profile(subject, azp string) (UserProfile, string, bool) {
	lookup := pm.oauth2Lookup.Load()

	// Try exact match first (both subject and azp)
	oauth2Lookup := (*lookup)
	if entry, ok := oauth2Lookup[oauth2Key{Subject: subject, Azp: azp}]; ok {
		return entry.UserProfile, entry.requiredScope, true
	}

	// Try subject-only match
	if entry, ok := oauth2Lookup[oauth2Key{Subject: subject}]; ok {
		return entry.UserProfile, entry.requiredScope, true
	}

	// Try azp-only match
	if entry, ok := oauth2Lookup[oauth2Key{Azp: azp}]; ok {
		return entry.UserProfile, entry.requiredScope, true
	}

	return UserProfile{}, "", false
}

// GetMTLSProfile returns the user profile for an mTLS identity
func (pm *PermissionsManager) GetMTLSProfile(identity string) (UserProfile, bool) {
	lookup := pm.mtlsLookup.Load()
	profile, ok := (*lookup)[identity]
	return profile, ok
}

// GetNKeyProfile returns the user profile for an NKey public key
func (pm *PermissionsManager) GetNKeyProfile(publicKey string) (UserProfile, bool) {
	lookup := pm.nkeyLookup.Load()
	profile, ok := (*lookup)[publicKey]
	return profile, ok
}

// HasSVIDEntries reports whether the loaded permissions define any SVID entries.
func (pm *PermissionsManager) HasSVIDEntries() bool {
	lookup := pm.svidLookup.Load()
	return lookup != nil && len(*lookup) > 0
}

// GetSVIDProfile returns the user profile for a DSX workload identity
func (pm *PermissionsManager) GetSVIDProfile(key SVIDKey) (UserProfile, bool) {
	lookup := pm.svidLookup.Load()
	if lookup == nil {
		return UserProfile{}, false
	}
	profile, ok := (*lookup)[key]
	return profile, ok
}

// GetNoAuthProfile returns the no-auth user profile if configured
func (pm *PermissionsManager) GetNoAuthProfile() (UserProfile, bool) {
	profile := pm.noauthProfile.Load()
	if profile == nil {
		return UserProfile{}, false
	}
	return *profile, true
}

// Close stops watching the permissions file
func (pm *PermissionsManager) Close() error {
	pm.stopWatch()
	<-pm.watchDone
	return nil
}
