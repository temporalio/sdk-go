package internal

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/workflowservice/v1"
)

var (
	metadataDisabled = workflowservice.GetSystemInfoResponse_Capabilities{}
	metadataEnabled  = workflowservice.GetSystemInfoResponse_Capabilities{
		SdkMetadata: true,
	}
)

func TestSDKFlagDefaultPolicy(t *testing.T) {
	policies := map[sdkFlag]sdkFlagPolicy{
		SDKFlagCancelAwaitTimerOnCondition:  nil,
		SDKFlagBlockedSelectorSignalReceive: sdkFlagEnabled{},
	}
	for _, version := range []string{"1.9.0", "2.0.0"} {
		t.Run(version, func(t *testing.T) {
			defaults := sdkFlagDefaults(version, policies)
			require.Contains(t, defaults, sdkFlag(SDKFlagCancelAwaitTimerOnCondition))
			require.False(t, defaults[SDKFlagCancelAwaitTimerOnCondition])
			require.True(t, defaults[SDKFlagBlockedSelectorSignalReceive])
		})
	}
}

func TestSDKFlagAdoptionTarget(t *testing.T) {
	const flag = SDKFlagBlockedSelectorSignalReceive
	policies := map[sdkFlag]sdkFlagPolicy{
		flag: sdkFlagAdoptAt{major: 1, minor: 10},
	}
	original := sdkFlagsAllowed[flag]
	t.Cleanup(func() { sdkFlagsAllowed[flag] = original })

	for _, tc := range []struct {
		name     string
		version  string
		override string
		eligible bool
	}{
		{name: "introduction", version: "1.9.0"},
		{name: "patch does not advance eligibility", version: "1.9.99"},
		{name: "target release", version: "1.10.0", eligible: true},
		{name: "prerelease on target line", version: "1.10.0-rc.1", eligible: true},
		{name: "later minor", version: "1.11.0", eligible: true},
		{name: "later major", version: "2.0.0", eligible: true},
		{name: "override opts in before target", version: "1.9.0", override: "1", eligible: true},
		{name: "override opts out at target", version: "1.10.0", override: "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEMPORAL_SDK_FLAG_5", tc.override)
			defaults := sdkFlagDefaults(tc.version, policies)
			loadFlagOverridesFromEnv(defaults)
			sdkFlagsAllowed[flag] = defaults[flag]

			require.Equal(t, sdkFlag(flag), sdkFlagFromUint(flag), "flag is known before its adoption target")
			flags := newSDKFlagSet(&metadataEnabled)
			require.False(t, flags.tryUse(flag, false), "replay cannot adopt even an eligible flag")
			require.Empty(t, flags.gatherNewSDKFlags())
			require.Equal(t, tc.eligible, flags.tryUse(flag, true))
			if tc.eligible {
				require.Equal(t, []sdkFlag{flag}, flags.gatherNewSDKFlags())
			} else {
				require.Empty(t, flags.gatherNewSDKFlags())
			}

			flags = newSDKFlagSet(&metadataDisabled)
			require.False(t, flags.tryUse(flag, true), "adoption requires SDK metadata support")
			flags.set(sdkFlagFromUint(flag))
			require.True(t, flags.tryUse(flag, false), "replay honors recorded flags")
			require.True(t, flags.tryUse(flag, true), "live tasks honor recorded flags")
			require.Empty(t, flags.gatherNewSDKFlags(), "recorded flags aren't sent again")
		})
	}
}

func TestLoadFlagOverridesFromEnv(t *testing.T) {
	tests := []struct {
		name    string
		envVal  string
		wantVal bool
	}{
		{"1 enables", "1", true},
		{"0 disables", "0", false},
		{"invalid value ignored", "true", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TEMPORAL_SDK_FLAG_5", tt.envVal)
			testFlags := map[sdkFlag]bool{
				SDKFlagBlockedSelectorSignalReceive: false,
			}
			loadFlagOverridesFromEnv(testFlags)

			val, ok := testFlags[SDKFlagBlockedSelectorSignalReceive]
			require.True(t, ok)
			require.Equal(t, tt.wantVal, val)
		})
	}
}

func TestSet(t *testing.T) {
	t.Run("metadata disabled keeps flags from history", func(t *testing.T) {
		flags := newSDKFlagSet(&metadataDisabled)
		flags.set(SDKFlagChildWorkflowErrorExecution)
		require.True(t, flags.currentFlags[SDKFlagChildWorkflowErrorExecution])
		require.Empty(t, flags.gatherNewSDKFlags(), "set() flags are not 'new'")
	})

	t.Run("metadata enabled keeps flags", func(t *testing.T) {
		flags := newSDKFlagSet(&metadataEnabled)
		flags.set(SDKFlagChildWorkflowErrorExecution)
		require.True(t, flags.currentFlags[SDKFlagChildWorkflowErrorExecution])
		require.Empty(t, flags.gatherNewSDKFlags(), "set() flags are not 'new'")
	})
}

func TestNewFlagsArePendingUntilRecorded(t *testing.T) {
	const flag = SDKFlagBlockedSelectorSignalReceive
	flags := newSDKFlagSet(&metadataEnabled)
	require.True(t, flags.tryUse(flag, true))
	// The server may discard any number of completions that carry the flag.
	for range 3 {
		require.Equal(t, []sdkFlag{flag}, flags.gatherNewSDKFlags())
		require.True(t, flags.tryUse(flag, false), "pending flags stay in use")
	}

	flags.set(SDKFlagChildWorkflowErrorExecution)
	require.Equal(t, []sdkFlag{flag}, flags.gatherNewSDKFlags(), "recording another flag doesn't confirm this one")

	flags.set(flag)
	require.Empty(t, flags.gatherNewSDKFlags())
	require.True(t, flags.tryUse(flag, true))
	require.Empty(t, flags.gatherNewSDKFlags(), "recorded flags aren't sent again")
}

func TestTryUse(t *testing.T) {
	tests := []struct {
		name        string
		capability  *workflowservice.GetSystemInfoResponse_Capabilities
		inHistory   bool
		record      bool
		flagDefault bool
		wantResult  bool
		wantNewFlag bool
	}{
		{
			name:        "in history returns true regardless of default or record",
			capability:  &metadataEnabled,
			inHistory:   true,
			record:      false,
			flagDefault: false,
			wantResult:  true,
			wantNewFlag: false,
		},
		{
			name:        "default=true record=true enables and records flag",
			capability:  &metadataEnabled,
			inHistory:   false,
			record:      true,
			flagDefault: true,
			wantResult:  true,
			wantNewFlag: true,
		},
		{
			name:        "default=true record=false returns false",
			capability:  &metadataEnabled,
			inHistory:   false,
			record:      false,
			flagDefault: true,
			wantResult:  false,
			wantNewFlag: false,
		},
		{
			name:        "default=false record=true returns false",
			capability:  &metadataEnabled,
			inHistory:   false,
			record:      true,
			flagDefault: false,
			wantResult:  false,
			wantNewFlag: false,
		},
		{
			name:        "metadata disabled in history returns true",
			capability:  &metadataDisabled,
			inHistory:   true,
			record:      false,
			flagDefault: false,
			wantResult:  true,
			wantNewFlag: false,
		},
		{
			name:        "metadata disabled record=true returns false",
			capability:  &metadataDisabled,
			inHistory:   false,
			record:      true,
			flagDefault: true,
			wantResult:  false,
			wantNewFlag: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := sdkFlagsAllowed[SDKFlagBlockedSelectorSignalReceive]
			defer func() { sdkFlagsAllowed[SDKFlagBlockedSelectorSignalReceive] = orig }()

			sdkFlagsAllowed[SDKFlagBlockedSelectorSignalReceive] = tt.flagDefault

			flags := newSDKFlagSet(tt.capability)
			if tt.inHistory {
				flags.set(SDKFlagBlockedSelectorSignalReceive)
			}

			result := flags.tryUse(SDKFlagBlockedSelectorSignalReceive, tt.record)

			require.Equal(t, tt.wantResult, result)
			_, isNew := flags.newFlags[SDKFlagBlockedSelectorSignalReceive]
			require.Equal(t, tt.wantNewFlag, isNew)
		})
	}
}
