package internal

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"go.temporal.io/api/workflowservice/v1"
)

// sdkFlag represents a flag used to help version the sdk internally to make breaking changes
// in workflow logic.
type sdkFlag uint32

const (
	SDKFlagUnset sdkFlag = 0
	// LimitChangeVersionSASize will limit the search attribute size of TemporalChangeVersion to 2048 when
	// calling GetVersion. If the limit is exceeded the search attribute is not updated.
	SDKFlagLimitChangeVersionSASize = 1
	// SDKFlagChildWorkflowErrorExecution return errors to child workflow execution future if the child workflow would
	// fail in the synchronous path.
	SDKFlagChildWorkflowErrorExecution = 2
	// SDKFlagProtocolMessageCommand uses ProtocolMessageCommands inserted into
	// a workflow task response's command set to order messages with respect to
	// commands.
	SDKFlagProtocolMessageCommand = 3
	// SDKPriorityUpdateHandling will cause update request to be handled before the main workflow method.
	// It will also cause the SDK to immediately handle updates when a handler is registered.
	SDKPriorityUpdateHandling = 4
	// SDKFlagBlockedSelectorSignalReceive will cause a signal to not be lost
	// when the Default path is blocked.
	SDKFlagBlockedSelectorSignalReceive = 5
	// SDKFlagCancelAwaitTimerOnCondition will cause AwaitWithTimeout and
	// AwaitWithOptions to cancel the timer when the condition is satisfied
	// before the timeout expires.
	SDKFlagCancelAwaitTimerOnCondition = 6
	// SDKFlagMemoUserDCEncode will use the user data converter when encoding a memo. If user data converter fails,
	// we will fallback onto the default data converter. If the default DC fails, the user DC error will be returned.
	SDKFlagMemoUserDCEncode               = 7
	SDKFlagWorkflowNewChannelLostMessages = 8
	// SDKFlagOrderedChildCancel preserves child-context creation order when
	// propagating cancellation.
	SDKFlagOrderedChildCancel = 9
	// SDKFlagAwaitWithOptionsCheckBeforeYield restores checking the condition before
	// yielding in AwaitWithTimeout and AwaitWithOptions.
	SDKFlagAwaitWithOptionsCheckBeforeYield sdkFlag = 10
	SDKFlagUnknown                                  = math.MaxUint32
)

type sdkReleaseLine struct {
	major, minor uint64
}

type sdkFlagPolicy interface {
	canAdoptAt(sdkReleaseLine) bool
}

type sdkFlagEnabled struct{}

func (sdkFlagEnabled) canAdoptAt(sdkReleaseLine) bool {
	return true
}

type sdkFlagAdoptAt sdkReleaseLine

func (target sdkFlagAdoptAt) canAdoptAt(current sdkReleaseLine) bool {
	return current.major > target.major || (current.major == target.major && current.minor >= target.minor)
}

// sdkFlagPolicies defines the default eligibility for new adoption of each flag.
// A nil policy registers a known flag without enabling it by default. For new
// flags, the adoption target is normally the next minor release after
// introduction. Patch releases do not advance eligibility.
// Env vars can override these at init time via TEMPORAL_SDK_FLAG_<ID>=1|0.
var sdkFlagPolicies = map[sdkFlag]sdkFlagPolicy{
	SDKFlagLimitChangeVersionSASize:         sdkFlagEnabled{},
	SDKFlagChildWorkflowErrorExecution:      sdkFlagEnabled{},
	SDKFlagProtocolMessageCommand:           sdkFlagEnabled{},
	SDKPriorityUpdateHandling:               sdkFlagEnabled{},
	SDKFlagBlockedSelectorSignalReceive:     sdkFlagEnabled{},
	SDKFlagCancelAwaitTimerOnCondition:      nil,
	SDKFlagMemoUserDCEncode:                 sdkFlagEnabled{},
	SDKFlagWorkflowNewChannelLostMessages:   sdkFlagEnabled{},
	SDKFlagOrderedChildCancel:               sdkFlagEnabled{},
	SDKFlagAwaitWithOptionsCheckBeforeYield: sdkFlagAdoptAt{major: 1, minor: 55},
}

var sdkFlagsAllowed = sdkFlagDefaults(SDKVersion, sdkFlagPolicies)

type sdkFlagReplayContext struct {
	sdkName    string
	sdkVersion string
}

type sdkFlagReplayCondition func(sdkFlagReplayContext) bool

var sdkFlagReplayConditions = map[sdkFlag]sdkFlagReplayCondition{
	SDKFlagAwaitWithOptionsCheckBeforeYield: awaitCheckBeforeYieldReplayPolicy,
}

func awaitCheckBeforeYieldReplayPolicy(ctx sdkFlagReplayContext) bool {
	if ctx.sdkVersion == "" {
		// Assume histories without an SDK version predate Go SDK 1.40. Server 1.21 can
		// persist SDK flags, but only Server 1.22 and later persist the SDK name and version.
		// An unflagged Go 1.40+ history written on Server 1.21 may have yielded first,
		// but will replay with check-before-yield if no SDK version was recorded.
		return ctx.sdkName == "" || ctx.sdkName == SDKName
	}
	return sdkVersionBefore(1, 40, 0)(ctx)
}

func parseSDKVersion(v string) (major, minor, patch uint64, ok bool) {
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	majorPart, rest, _ := strings.Cut(v, ".")
	minorPart, patchPart, _ := strings.Cut(rest, ".")
	major, majorErr := strconv.ParseUint(majorPart, 10, 64)
	minor, minorErr := strconv.ParseUint(minorPart, 10, 64)
	patch, patchErr := strconv.ParseUint(patchPart, 10, 64)
	return major, minor, patch, majorErr == nil && minorErr == nil && patchErr == nil
}

func sdkVersionBefore(major, minor, patch uint64) sdkFlagReplayCondition {
	return func(ctx sdkFlagReplayContext) bool {
		if ctx.sdkName != "" && ctx.sdkName != SDKName {
			return false
		}
		sdkMajor, sdkMinor, sdkPatch, ok := parseSDKVersion(ctx.sdkVersion)
		if !ok {
			return false
		}
		if sdkMajor != major {
			return sdkMajor < major
		}
		if sdkMinor != minor {
			return sdkMinor < minor
		}
		return sdkPatch < patch
	}
}

func init() {
	loadFlagOverridesFromEnv(sdkFlagsAllowed)
}

func sdkFlagDefaults(version string, policies map[sdkFlag]sdkFlagPolicy) map[sdkFlag]bool {
	var current sdkReleaseLine
	if _, err := fmt.Sscanf(version, "%d.%d.", &current.major, &current.minor); err != nil {
		panic(fmt.Sprintf("invalid SDK version %q: %v", version, err))
	}

	defaults := make(map[sdkFlag]bool, len(policies))
	for flag, policy := range policies {
		defaults[flag] = policy != nil && policy.canAdoptAt(current)
	}
	return defaults
}

// loadFlagOverridesFromEnv loads flag overrides from environment variables into the provided map.
// Env var format: TEMPORAL_SDK_FLAG_<FLAG_ID>=1|0
// Example: TEMPORAL_SDK_FLAG_5=1 (enables SDKFlagBlockedSelectorSignalReceive)
//
// NOTE: Using env vars to set flags is strongly discouraged, but this utility is built in
// as an emergency mechanism in case there is an unanticipated bug with a flag flip, so
// users would not have to wait until the next release to upgrade.
func loadFlagOverridesFromEnv(defaults map[sdkFlag]bool) {
	for flag := range defaults {
		envKey := fmt.Sprintf("TEMPORAL_SDK_FLAG_%d", flag)
		if val := os.Getenv(envKey); val != "" {
			switch val {
			case "1":
				defaults[flag] = true
			case "0":
				defaults[flag] = false
			}
		}
	}
}

func sdkFlagFromUint(value uint32) sdkFlag {
	flag := sdkFlag(value)
	if _, ok := sdkFlagsAllowed[flag]; ok {
		return flag
	}
	return SDKFlagUnknown
}

func (f sdkFlag) isValid() bool {
	_, ok := sdkFlagsAllowed[f]
	return ok
}

// sdkFlags represents all the flags that are currently set in a workflow execution.
type sdkFlags struct {
	capabilities *workflowservice.GetSystemInfoResponse_Capabilities
	replayCtx    sdkFlagReplayContext
	// Flags that have been received from the server
	currentFlags map[sdkFlag]bool
	// Flags that have been set this WFT that have not been sent to the server.
	// Keep track of them separately so we know what to send to the server.
	newFlags map[sdkFlag]bool
}

func newSDKFlagSet(capabilities *workflowservice.GetSystemInfoResponse_Capabilities) *sdkFlags {
	return &sdkFlags{
		capabilities: capabilities,
		currentFlags: make(map[sdkFlag]bool),
		newFlags:     make(map[sdkFlag]bool),
	}
}

func (sf *sdkFlags) setReplayContext(sdkName, sdkVersion string) {
	sf.replayCtx = sdkFlagReplayContext{sdkName: sdkName, sdkVersion: sdkVersion}
}

// tryUse returns true if this flag may currently be used.
func (sf *sdkFlags) tryUse(flag sdkFlag, record bool) bool {
	if sf.currentFlags[flag] || sf.newFlags[flag] {
		return true
	}

	if !record {
		cond := sdkFlagReplayConditions[flag]
		return cond != nil && cond(sf.replayCtx)
	}

	if !sf.capabilities.GetSdkMetadata() {
		return false
	}

	if !sdkFlagsAllowed[flag] {
		return false
	}

	sf.newFlags[flag] = true
	return true
}

// set marks a flag as in current use regardless of replay status.
func (sf *sdkFlags) set(flags ...sdkFlag) {
	for _, flag := range flags {
		sf.currentFlags[flag] = true
	}
}

// markSDKFlagsSent marks all sdk flags as sent to the server.
func (sf *sdkFlags) markSDKFlagsSent() {
	for flag := range sf.newFlags {
		sf.currentFlags[flag] = true
	}
	sf.newFlags = make(map[sdkFlag]bool)
}

// gatherNewSDKFlags returns all sdkFlagsAllowed set since the last call to markSDKFlagsSent.
func (sf *sdkFlags) gatherNewSDKFlags() []sdkFlag {
	flags := make([]sdkFlag, 0, len(sf.newFlags))
	for flag := range sf.newFlags {
		flags = append(flags, flag)
	}
	return flags
}
