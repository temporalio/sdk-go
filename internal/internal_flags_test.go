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

func TestParseSDKVersion(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    [3]uint64
		ok      bool
	}{
		{version: "1.40.0", want: [3]uint64{1, 40, 0}, ok: true},
		{version: "12.345.678-rc.1+build", want: [3]uint64{12, 345, 678}, ok: true},
		{version: "1.40.1+build", want: [3]uint64{1, 40, 1}, ok: true},
		{version: ""},
		{version: "1.40"},
		{version: "1.40.x"},
		{version: "1.40.0extra"},
		{version: "1.40.0.1"},
		{version: "18446744073709551616.40.0"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			major, minor, patch, ok := parseSDKVersion(tc.version)
			require.Equal(t, tc.ok, ok)
			if ok {
				require.Equal(t, tc.want, [3]uint64{major, minor, patch})
			}
		})
	}
}

func TestSDKFlagVersionBefore(t *testing.T) {
	for _, tc := range []struct {
		sdkName, version string
		before           bool
	}{
		{sdkName: SDKName, version: "1.39.9", before: true},
		{sdkName: SDKName, version: "1.40.0"},
		{sdkName: SDKName, version: "1.40.1"},
		{sdkName: SDKName, version: "1.46.0"},
		{sdkName: SDKName, version: "2.0.0"},
		{sdkName: SDKName, version: "1.40.0-rc.1"},
		{sdkName: SDKName, version: "1.39.9-rc.1", before: true},
		{sdkName: SDKName, version: ""},
		{sdkName: SDKName, version: "malformed"},
		{sdkName: "", version: "1.39.9", before: true},
		{sdkName: "temporal-typescript", version: "1.39.9"},
		{sdkName: "temporal-typescript", version: ""},
	} {
		t.Run(tc.sdkName+"/"+tc.version, func(t *testing.T) {
			ctx := sdkFlagReplayContext{sdkName: tc.sdkName, sdkVersion: tc.version}
			require.Equal(t, tc.before, sdkVersionBefore(1, 40, 0)(ctx))
		})
	}
}

func TestSDKFlagAwaitWithOptionsReplayPolicy(t *testing.T) {
	policy := sdkFlagReplayConditions[SDKFlagAwaitWithOptionsCheckBeforeYield]
	for _, tc := range []struct {
		sdkName, version string
		checkBeforeYield bool
	}{
		{checkBeforeYield: true},
		{sdkName: SDKName, checkBeforeYield: true},
		{sdkName: SDKName, version: "custom-build"},
		{sdkName: SDKName, version: "1.39.x"},
		{sdkName: "temporal-typescript"},
	} {
		t.Run(tc.sdkName+"/"+tc.version, func(t *testing.T) {
			require.Equal(t, tc.checkBeforeYield, policy(sdkFlagReplayContext{sdkName: tc.sdkName, sdkVersion: tc.version}))
		})
	}
}

func TestSDKFlagAwaitWithOptionsAdoption(t *testing.T) {
	const flag = SDKFlagAwaitWithOptionsCheckBeforeYield
	for _, version := range []string{"1.53.0", "1.54.0", "1.54.99"} {
		defaults := sdkFlagDefaults(version, sdkFlagPolicies)
		require.Contains(t, defaults, flag)
		require.False(t, defaults[flag], "adoption in %s", version)
	}
	require.True(t, sdkFlagDefaults("1.55.0", sdkFlagPolicies)[flag])
}

func TestTryUseReplayCondition(t *testing.T) {
	const flag = SDKFlagAwaitWithOptionsCheckBeforeYield
	flags := newSDKFlagSet(&metadataDisabled)
	require.True(t, flags.tryUse(flag, false), "fall back to pre-1.40 behavior without SDK metadata")
	flags.setReplayContext(SDKName, "1.39.9")
	require.True(t, flags.tryUse(flag, false))
	require.Empty(t, flags.currentFlags)
	require.Empty(t, flags.gatherNewSDKFlags())

	flags.setReplayContext(SDKName, "1.40.0")
	require.False(t, flags.tryUse(flag, false), "evaluate the condition using the current task's SDK version")
	flags.set(flag)
	require.True(t, flags.tryUse(flag, false), "recorded flags take precedence over replay conditions")
}

func TestTryUseWithoutSDKMetadata(t *testing.T) {
	const flag = SDKFlagAwaitWithOptionsCheckBeforeYield
	flags := newSDKFlagSet(&metadataDisabled)
	require.False(t, flags.tryUse(flag, true), "live execution cannot adopt the correction without SDK metadata support")
	require.False(t, flags.tryUse(SDKFlagCancelAwaitTimerOnCondition, true))
	require.Empty(t, flags.currentFlags)
	require.Empty(t, flags.gatherNewSDKFlags())

	coldReplay := newSDKFlagSet(&metadataDisabled)
	require.True(t, coldReplay.tryUse(flag, false))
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
