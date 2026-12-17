package test_test

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/operatorservice/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/contrib/envconfig"
	"go.temporal.io/sdk/converter"
	ilog "go.temporal.io/sdk/internal/log"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

type (
	// Config contains the integration test configuration
	Config struct {
		ServiceAddr             string
		ServiceHTTPAddr         string
		maxWorkflowCacheSize    int
		Debug                   bool
		Namespace               string
		ShouldRegisterNamespace bool
		TLS                     *tls.Config
	}
	// context.WithValue need this type instead of basic type string to avoid lint error
	contextKey               string
	ConfigAndClientSuiteBase struct {
		config Config
		// When set, envConfigClientOptions is the authoritative source for clients.
		// config is only its initial projection for test setup and lifecycle logic.
		// Later changes to config do not affect clients in this mode.
		envConfigClientOptions *client.Options
		client                 client.Client
		taskQueueName          string
	}
	ConfigureConfigCallback func(*Config)
	ConfigureClientOptions  func(*client.Options)
	ConfigureWorkerOptions  func(*worker.Options)
)

var taskQueuePrefix = "tq-" + uuid.NewString()

// NewConfig creates new Config instance
func NewConfig(configCallbacks ...ConfigureConfigCallback) Config {
	cfg := newDefaultConfig()
	applyConfigCallbacks(&cfg, configCallbacks)
	applyHarnessEnvironmentOverrides(&cfg)
	return cfg
}

func (ts *ConfigAndClientSuiteBase) initConfig() {
	if envConfigEnabled() {
		options := loadEnvConfigClientOptions()
		ts.config = newConfigFromClientOptions(options)
		ts.envConfigClientOptions = &options
		return
	}
	ts.config = NewConfig()
	ts.envConfigClientOptions = nil
}

func newDefaultConfig() Config {
	return Config{
		ServiceAddr:             client.DefaultHostPort,
		ServiceHTTPAddr:         "localhost:7243",
		maxWorkflowCacheSize:    10000,
		Namespace:               "integration-test-namespace",
		ShouldRegisterNamespace: true,
	}
}

func applyHarnessEnvironmentOverrides(cfg *Config) {
	if addr := getEnvServiceAddr(); addr != "" {
		cfg.ServiceAddr = addr
	}
	applySharedConfig(cfg)
	if os.Getenv("TEMPORAL_NAMESPACE") != "" {
		cfg.Namespace = os.Getenv("TEMPORAL_NAMESPACE")
		cfg.ShouldRegisterNamespace = false
	}
	if os.Getenv("TEMPORAL_CLIENT_CERT") != "" || os.Getenv("TEMPORAL_CLIENT_KEY") != "" {
		log.Print("Using custom client certificate")
		cert, err := tls.X509KeyPair([]byte(os.Getenv("TEMPORAL_CLIENT_CERT")), []byte(os.Getenv("TEMPORAL_CLIENT_KEY")))
		if err != nil {
			panic(fmt.Sprintf("Failed loading client cert: %v", err))
		}
		cfg.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	}
}

func loadEnvConfigClientOptions() client.Options {
	options, err := envconfig.LoadDefaultClientOptions()
	if err != nil {
		panic(fmt.Sprintf("Failed loading envconfig: %v", err))
	}
	if options.HostPort == "" {
		options.HostPort = client.DefaultHostPort
	}
	if options.Namespace == "" {
		options.Namespace = client.DefaultNamespace
	}
	return options
}

func newConfigFromClientOptions(options client.Options) Config {
	cfg := newDefaultConfig()
	cfg.ServiceAddr = options.HostPort
	cfg.Namespace = options.Namespace
	cfg.ShouldRegisterNamespace = false
	cfg.TLS = options.ConnectionOptions.TLS
	applySharedConfig(&cfg)
	return cfg
}

func applyConfigCallbacks(cfg *Config, configCallbacks []ConfigureConfigCallback) {
	for _, configure := range configCallbacks {
		configure(cfg)
	}
}

func applySharedConfig(cfg *Config) {
	if addr := strings.TrimSpace(os.Getenv("SERVICE_HTTP_ADDR")); addr != "" {
		cfg.ServiceHTTPAddr = addr
	}
	if siz := getEnvCacheSize(); siz != "" {
		asInt, err := strconv.Atoi(siz)
		if err != nil {
			panic("Sticky cache size must be an integer, was: " + siz)
		}
		cfg.maxWorkflowCacheSize = asInt
	}
	worker.SetStickyWorkflowCacheSize(cfg.maxWorkflowCacheSize)
	if debug := getDebug(); debug != "" {
		cfg.Debug = debug == "true"
	}
}

func (cfg Config) toClientOptions() client.Options {
	return client.Options{
		HostPort:  cfg.ServiceAddr,
		Namespace: cfg.Namespace,
		ConnectionOptions: client.ConnectionOptions{
			TLS: cfg.TLS,
		},
	}
}

func WithNamespace(ns string) ConfigureConfigCallback {
	return func(c *Config) { c.Namespace = ns }
}

func WithServiceAddr(addr string) ConfigureConfigCallback {
	return func(c *Config) { c.ServiceAddr = addr }
}

func WithServiceHTTPAddr(addr string) ConfigureConfigCallback {
	return func(c *Config) { c.ServiceHTTPAddr = addr }
}

func getEnvServiceAddr() string {
	return strings.TrimSpace(os.Getenv("SERVICE_ADDR"))
}

func getEnvCacheSize() string {
	return strings.ToLower(strings.TrimSpace(os.Getenv("WORKFLOW_CACHE_SIZE")))
}

func getDebug() string {
	return strings.ToLower(strings.TrimSpace(os.Getenv("DEBUG")))
}

func envConfigEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("TEMPORAL_TEST_ENV_CONFIG_SERVER")), "true")
}

type cloudTestSkipReason string

const (
	cloudRequiresLocalServer  cloudTestSkipReason = "requires_local_server"
	cloudRequiresProvisioning cloudTestSkipReason = "requires_cloud_provisioning"
	cloudNeedsAdaptation      cloudTestSkipReason = "needs_cloud_adaptation"
)

func skipOnCloud(t testing.TB, reason cloudTestSkipReason, rationale string) {
	t.Helper()
	if cloudTestEnabled() {
		t.Skipf("skipped on Cloud (%s): %s", reason, rationale)
	}
}

func cloudTestEnabled() bool {
	value := strings.TrimSpace(os.Getenv("TEMPORAL_IS_CLOUD_TESTS"))
	if value == "" {
		return false
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		panic(fmt.Sprintf("TEMPORAL_IS_CLOUD_TESTS must be a boolean, was %q", value))
	}
	return enabled
}

func TestCloudTestEnabled(t *testing.T) {
	t.Setenv("TEMPORAL_IS_CLOUD_TESTS", "")
	if cloudTestEnabled() {
		t.Fatal("expected Cloud test mode to be disabled by default")
	}
	t.Setenv("TEMPORAL_IS_CLOUD_TESTS", "true")
	if !cloudTestEnabled() {
		t.Fatal("expected Cloud test mode to be enabled")
	}
	t.Setenv("TEMPORAL_IS_CLOUD_TESTS", "false")
	if cloudTestEnabled() {
		t.Fatal("expected Cloud test mode to be disabled")
	}
	t.Setenv("TEMPORAL_IS_CLOUD_TESTS", "sometimes")
	defer func() {
		if recovered := recover(); recovered == nil {
			t.Fatal("expected invalid TEMPORAL_IS_CLOUD_TESTS to panic")
		}
	}()
	cloudTestEnabled()
}

// WaitForTCP waits until target tcp address is available.
func WaitForTCP(timeout time.Duration, addr string) error {
	var d net.Dialer
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("failed to wait until %s: %v", addr, ctx.Err())
		default:
			conn, err := d.DialContext(ctx, "tcp", addr)
			if err != nil {
				continue
			}
			_ = conn.Close()
			return nil
		}
	}
}

// keysPropagator propagates the list of keys across a workflow,
// interpreting the payloads as strings.
// TODO: BORROWED FROM 'internal' PACKAGE TESTS.
// TODO: remove code duplication.
type keysPropagator struct {
	keys []string
}

// NewKeysPropagator returns a context propagator that propagates a set of
// string key-value pairs across a workflow
func NewKeysPropagator(keys []string) workflow.ContextPropagator {
	return &keysPropagator{keys}
}

// Inject injects values from context into headers for propagation
func (s *keysPropagator) Inject(ctx context.Context, writer workflow.HeaderWriter) error {
	for _, key := range s.keys {
		value, ok := ctx.Value(contextKey(key)).(string)
		if !ok {
			continue
		}
		encodedValue, err := converter.GetDefaultDataConverter().ToPayload(value)
		if err != nil {
			return err
		}
		writer.Set(key, encodedValue)
	}
	return nil
}

// InjectFromWorkflow injects values from context into headers for propagation
func (s *keysPropagator) InjectFromWorkflow(ctx workflow.Context, writer workflow.HeaderWriter) error {
	for _, key := range s.keys {
		value, ok := ctx.Value(contextKey(key)).(string)
		if !ok {
			continue
		}
		encodedValue, err := converter.GetDefaultDataConverter().ToPayload(value)
		if err != nil {
			return err
		}
		writer.Set(key, encodedValue)
	}
	return nil
}

// Extract extracts values from headers and puts them into context
func (s *keysPropagator) Extract(ctx context.Context, reader workflow.HeaderReader) (context.Context, error) {
	for _, key := range s.keys {
		value, ok := reader.Get(key)
		if !ok {
			// If key that should be propagated doesn't exist in the header, ignore the key.
			continue
		}
		var decodedValue string
		err := converter.GetDefaultDataConverter().FromPayload(value, &decodedValue)
		if err != nil {
			return ctx, err
		}
		ctx = context.WithValue(ctx, contextKey(key), decodedValue)
	}
	return ctx, nil
}

// ExtractToWorkflow extracts values from headers and puts them into context
func (s *keysPropagator) ExtractToWorkflow(ctx workflow.Context, reader workflow.HeaderReader) (workflow.Context, error) {
	for _, key := range s.keys {
		value, ok := reader.Get(key)
		if !ok {
			// If key that should be propagated doesn't exist in the header, ignore the key.
			continue
		}
		var decodedValue string
		err := converter.GetDefaultDataConverter().FromPayload(value, &decodedValue)
		if err != nil {
			return ctx, err
		}
		ctx = workflow.WithValue(ctx, contextKey(key), decodedValue)
	}
	return ctx, nil
}

func (ts *ConfigAndClientSuiteBase) InitConfigAndNamespace() error {
	ts.initConfig()
	return ts.InitNamespace()
}

// InitNamespace prepares the configured namespace, reusing ts.client if it is already initialized.
func (ts *ConfigAndClientSuiteBase) InitNamespace() error {
	var err error
	err = WaitForTCP(time.Minute, ts.config.ServiceAddr)
	if err != nil {
		return err
	}
	if ts.config.ShouldRegisterNamespace {
		if err = ts.registerNamespace(); err != nil {
			return fmt.Errorf("unable to register namespace: %w", err)
		} else if err = ts.ensureSearchAttributes(); err != nil {
			return fmt.Errorf("unable to ensure search attributes: %w", err)
		}
	}
	return nil
}

// InitClient initializes ts.client according to ts.config with the same
// defaults as newIntegrationTestClient.
func (ts *ConfigAndClientSuiteBase) InitClient(clientOpts ...ConfigureClientOptions) error {
	var err error
	if ts.client != nil {
		return nil
	}
	ts.client, err = ts.newIntegrationTestClient(clientOpts...)
	return err
}

// newIntegrationTestClient creates a client according to ts.config with heartbeats disabled
// and an extended GetSystemInfoTimeout.
func (ts *ConfigAndClientSuiteBase) newIntegrationTestClient(clientOpts ...ConfigureClientOptions) (client.Client, error) {
	return ts.newDefaultClient(func(options *client.Options) {
		options.ConnectionOptions.GetSystemInfoTimeout = ctxTimeout
		options.WorkerHeartbeatInterval = -1
		for _, opt := range clientOpts {
			opt(options)
		}
	})
}

// newDefaultClient creates a client according to ts.config with SDK defaults.
func (ts *ConfigAndClientSuiteBase) newDefaultClient(clientOpts ...ConfigureClientOptions) (client.Client, error) {
	return client.Dial(ts.newDefaultClientOptions(clientOpts...))
}

// newDefaultClientContext creates a client according to ts.config with SDK defaults,
// using ctx while dialing.
func (ts *ConfigAndClientSuiteBase) newDefaultClientContext(
	ctx context.Context,
	clientOpts ...ConfigureClientOptions,
) (client.Client, error) {
	return client.DialContext(ctx, ts.newDefaultClientOptions(clientOpts...))
}

func (ts *ConfigAndClientSuiteBase) newDefaultClientOptions(clientOpts ...ConfigureClientOptions) client.Options {
	var options client.Options
	if ts.envConfigClientOptions == nil {
		options = ts.config.toClientOptions()
	} else {
		options = *ts.envConfigClientOptions
	}
	if options.Logger == nil {
		options.Logger = ilog.NewDefaultLogger()
	}
	for _, opt := range clientOpts {
		opt(&options)
	}
	return options
}

func SimplestWorkflow(_ workflow.Context) error {
	return nil
}

func TestRegisterNamespaceClientOwnership(t *testing.T) {
	skipOnCloud(t, cloudRequiresProvisioning, "registers a fresh namespace")
	if envConfigEnabled() {
		t.Skip("envconfig uses a pre-provisioned namespace")
	}

	for _, tc := range []struct {
		name             string
		initializeClient bool
	}{
		{name: "temporary client"},
		{name: "existing suite client", initializeClient: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := ConfigAndClientSuiteBase{config: NewConfig()}
			ts.config.Namespace = "registration-test-" + uuid.NewString()
			t.Cleanup(func() {
				if ts.client != nil {
					ts.client.Close()
				}
			})
			if tc.initializeClient {
				require.NoError(t, ts.InitClient())
			}
			suiteClient := ts.client

			require.NoError(t, ts.registerNamespace())
			require.True(t, ts.client == suiteClient, "registerNamespace changed the suite client")
			if suiteClient != nil {
				ctx, cancel := context.WithTimeout(t.Context(), ctxTimeout)
				defer cancel()
				_, err := suiteClient.DescribeTaskQueue(ctx, taskQueuePrefix, enumspb.TASK_QUEUE_TYPE_WORKFLOW)
				require.NoError(t, err)
			}
		})
	}
}

func (ts *ConfigAndClientSuiteBase) registerNamespace() error {
	namespaceClient, err := client.NewNamespaceClient(client.Options{
		HostPort:          ts.config.ServiceAddr,
		ConnectionOptions: client.ConnectionOptions{TLS: ts.config.TLS},
	})
	if err != nil {
		return fmt.Errorf("unable to create namespace client: %w", err)
	}
	defer namespaceClient.Close()

	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	err = namespaceClient.Register(ctx, &workflowservice.RegisterNamespaceRequest{
		Namespace:                        ts.config.Namespace,
		WorkflowExecutionRetentionPeriod: durationpb.New(1 * 24 * time.Hour),
	})
	if _, ok := err.(*serviceerror.NamespaceAlreadyExists); ok {
		return nil
	}
	if err != nil {
		return fmt.Errorf("unable to call register namespace: %w", err)
	}
	probeClient := ts.client
	if probeClient == nil {
		probeClient, err = ts.newIntegrationTestClient()
		if err != nil {
			return fmt.Errorf("unable to create namespace readiness probe client: %w", err)
		}
		defer probeClient.Close()
	}

	probeCtx, cancelProbe := context.WithTimeout(context.Background(), time.Minute)
	defer cancelProbe()
	retry := time.NewTicker(time.Second)
	defer retry.Stop()
	for {
		// DescribeTaskQueue resolves the namespace through the frontend's registry.
		_, err := probeClient.DescribeTaskQueue(probeCtx, taskQueuePrefix, enumspb.TASK_QUEUE_TYPE_WORKFLOW)
		if err == nil {
			return nil
		}
		var notFound *serviceerror.NamespaceNotFound
		if !errors.As(err, &notFound) {
			return fmt.Errorf("check readiness of namespace %q: %w", ts.config.Namespace, err)
		}

		select {
		case <-probeCtx.Done():
			return fmt.Errorf("wait for namespace %q readiness: %w", ts.config.Namespace, probeCtx.Err())
		case <-retry.C:
		}
	}
}

func (ts *ConfigAndClientSuiteBase) ensureSearchAttributes() error {
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	// We have to create a client specifically for this call and close it after
	// this call because it may not get closed externally and can trip the
	// goroutine leak detector.
	client, err := ts.newIntegrationTestClient()
	if err != nil {
		return fmt.Errorf("unable to create client: %w", err)
	}
	defer client.Close()

	// Add CustomKeywordField and CustomStringField attribute if not already present
	saResp, err := client.OperatorService().ListSearchAttributes(ctx, &operatorservice.ListSearchAttributesRequest{
		Namespace: ts.config.Namespace,
	})
	if err != nil {
		return fmt.Errorf("failed checking search attributes: %w", err)
	} else if _, ok := saResp.CustomAttributes["CustomKeywordField"]; ok {
		return nil
	}
	_, err = client.OperatorService().AddSearchAttributes(ctx, &operatorservice.AddSearchAttributesRequest{
		Namespace: ts.config.Namespace,
		SearchAttributes: map[string]enumspb.IndexedValueType{
			"CustomKeywordField": enumspb.INDEXED_VALUE_TYPE_KEYWORD,
			"CustomStringField":  enumspb.INDEXED_VALUE_TYPE_TEXT,
		},
	})
	if err != nil {
		return fmt.Errorf("failed adding search attribute: %w", err)
	}
	return nil
}

// executeWorkflow executes a given workflow and waits for the result.
func (ts *ConfigAndClientSuiteBase) executeWorkflow(
	wfID string, wfFunc any, retValPtr any, args ...any) error {
	return ts.executeWorkflowWithOptions(executeWorkflowOptions{
		ID:       wfID,
		Workflow: wfFunc,
		Result:   retValPtr,
		Args:     args,
	})
}

type executeWorkflowOptions struct {
	ID       string
	Workflow any
	Result   any
	Args     []any
}

func (ts *ConfigAndClientSuiteBase) executeWorkflowWithOptions(options executeWorkflowOptions) error {
	startOptions := ts.startWorkflowOptions(options.ID)
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()
	run, err := ts.client.ExecuteWorkflow(ctx, startOptions, options.Workflow, options.Args...)
	if err != nil {
		return err
	}
	err = run.Get(ctx, options.Result)
	if ts.config.Debug {
		iter := ts.client.GetWorkflowHistory(ctx, startOptions.ID, run.GetRunID(), false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		for iter.HasNext() {
			event, err1 := iter.Next()
			if err1 != nil {
				break
			}
			fmt.Println(event.String())
		}
	}
	return err
}

func (ts *ConfigAndClientSuiteBase) startWorkflowOptions(wfID string) client.StartWorkflowOptions {
	var wfOptions = client.StartWorkflowOptions{
		ID:                       wfID,
		TaskQueue:                ts.taskQueueName,
		WorkflowExecutionTimeout: 15 * time.Second,
		WorkflowTaskTimeout:      time.Second,
		WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
	}
	if wfID == CronWorkflowID {
		wfOptions.CronSchedule = "@every 1s"
	}
	return wfOptions
}
