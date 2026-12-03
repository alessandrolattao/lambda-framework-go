package framework

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testRegion is the AWS region the tests configure.
const testRegion = "eu-west-1"

func TestAccessors_CreateEachClientOnFirstUseAndReuseIt(t *testing.T) {
	t.Setenv("AWS_REGION", testRegion)
	c := New()
	require.Nil(t, c.clients.s3, "New creates no client")

	first, err := c.S3(t.Context())
	require.NoError(t, err)
	require.NotNil(t, first)
	again, err := c.S3(t.Context())
	require.NoError(t, err)
	assert.Same(t, first, again, "a later call reuses the client of the first")

	bus, err := c.EventBridge(t.Context())
	require.NoError(t, err)
	assert.NotNil(t, bus)
	machine, err := c.SFN(t.Context())
	require.NoError(t, err)
	assert.NotNil(t, machine)
	table, err := c.Dynamo(t.Context())
	require.NoError(t, err)
	assert.NotNil(t, table)
	assert.Nil(t, c.clients.websocket, "a client never asked for is never created")
}

func TestAccessors_ShareOneAWSConfig(t *testing.T) {
	t.Setenv("AWS_REGION", testRegion)
	c := New()

	_, err := c.EventBridge(t.Context())
	require.NoError(t, err)
	loaded := c.clients.awsConfig
	require.NotNil(t, loaded)
	_, err = c.Dynamo(t.Context())
	require.NoError(t, err)
	assert.Same(t, loaded, c.clients.awsConfig, "the config is loaded once")

	cfg, err := c.AWSConfig(t.Context())
	require.NoError(t, err)
	assert.Equal(t, testRegion, cfg.Region)
}

func TestWebsocket_NeedsTheEndpoint(t *testing.T) {
	t.Setenv("AWS_REGION", testRegion)
	t.Setenv("WS_ENDPOINT", "")
	c := New()

	_, err := c.Websocket(t.Context())
	require.ErrorIs(t, err, errNoWebsocketEndpoint)

	t.Setenv("WS_ENDPOINT", "https://abc.execute-api.eu-west-1.amazonaws.com/live")
	client, err := c.Websocket(t.Context())
	require.NoError(t, err, "a failed call stores nothing, so the next one tries again")
	assert.NotNil(t, client)
}

func TestAccessors_OfAHandBuiltContainerCreateNothing(t *testing.T) {
	t.Parallel()
	c := &Container{Logger: quietLogger()}

	_, err := c.S3(t.Context())
	require.ErrorIs(t, err, errAssembledByHand)
	_, err = c.EventBridge(t.Context())
	require.ErrorIs(t, err, errAssembledByHand)
	_, err = c.SFN(t.Context())
	require.ErrorIs(t, err, errAssembledByHand)
	_, err = c.Dynamo(t.Context())
	require.ErrorIs(t, err, errAssembledByHand)
	_, err = c.Websocket(t.Context())
	require.ErrorIs(t, err, errAssembledByHand)
	_, err = c.DB(t.Context())
	require.ErrorIs(t, err, errAssembledByHand)
	_, err = c.AWSConfig(t.Context())
	require.ErrorIs(t, err, errAssembledByHand)
	require.NoError(t, c.Close(t.Context()), "there is nothing to close")
}

func TestWithOptions_GiveTheFakesBack(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("DSQL_ENDPOINT", "")
	bus := eventbridge.NewFromConfig(aws.Config{Region: testRegion})
	machine := sfn.NewFromConfig(aws.Config{Region: testRegion})
	pool, err := pgxpool.New(t.Context(), "postgres://u:p@db.example.com:5432/app")
	require.NoError(t, err, "pgxpool connects lazily, so the pool exists without a server")
	t.Cleanup(pool.Close)
	c := New(WithEventBridge(bus), WithSFN(machine), WithDB(pool))

	gotBus, err := c.EventBridge(t.Context())
	require.NoError(t, err)
	assert.Same(t, bus, gotBus)
	gotMachine, err := c.SFN(t.Context())
	require.NoError(t, err)
	assert.Same(t, machine, gotMachine)
	gotPool, err := c.DB(t.Context())
	require.NoError(t, err)
	assert.Same(t, pool, gotPool, "the test's pool, though no database is configured")
	assert.Nil(t, c.clients.awsConfig, "a fake needs no AWS config")
}

func TestAWSConfig_RetriesAfterAFailure(t *testing.T) {
	t.Setenv("AWS_REGION", testRegion)
	t.Setenv("AWS_PROFILE", "profile-that-does-not-exist")
	c := New()

	_, err := c.EventBridge(t.Context())
	require.Error(t, err, "a broken AWS config fails the call")
	assert.Nil(t, c.clients.eventBridge)

	t.Setenv("AWS_PROFILE", "")
	bus, err := c.EventBridge(t.Context())
	require.NoError(t, err, "the next call tries again")
	assert.NotNil(t, bus)
}

func TestAccessors_ConcurrentFirstCallsCreateOneClient(t *testing.T) {
	t.Setenv("AWS_REGION", testRegion)
	c := New()
	c.Logger = quietLogger()

	var seen sync.Map // the S3 clients the invocations got
	h := c.Consume(func(ctx context.Context, inv *Container, _ events.CloudWatchEvent) error {
		client, err := inv.S3(ctx)
		if err != nil {
			return err
		}
		seen.Store(client, true)
		return nil
	})

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			assert.NoError(t, h.Call(lambdaContext(t), events.CloudWatchEvent{}))
		})
	}
	wg.Wait()

	clients := 0
	for client := range seen.Range {
		assert.NotNil(t, client)
		clients++
	}
	assert.Equal(t, 1, clients, "every invocation shares the client of the first call")
}

func TestOptions(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://env@db.example.com/app")

	assert.Equal(t, "postgres://env@db.example.com/app", New().clients.databaseURL, "DATABASE_URL by default")
	assert.Equal(t, "postgres://code@db.example.com/app",
		New(WithDatabaseURL("postgres://code@db.example.com/app")).clients.databaseURL, "the option wins")
	assert.Equal(t, 1, New(WithTrustedProxies(1)).trustedProxies)
	assert.Zero(t, New(WithTrustedProxies(-3)).trustedProxies, "a negative count trusts nothing")
}

func TestDB_WithoutADatabaseIsAnError(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("DSQL_ENDPOINT", "")
	c := New()

	_, err := c.DB(t.Context())
	require.ErrorIs(t, err, errNoDatabase)
	assert.ErrorContains(t, err, "DSQL_ENDPOINT", "the error says what to set")
}

func TestDB_OpensThePoolOnceAndCloseReleasesIt(t *testing.T) {
	t.Setenv("DSQL_ENDPOINT", "")
	c := New(WithDatabaseURL("postgres://u:p@db.example.com:5432/app"), WithDatabaseHost("localhost", "15432"))

	pool, err := c.DB(t.Context())
	require.NoError(t, err, "pgxpool connects lazily, so the pool exists without a server")
	assert.Equal(t, "localhost", pool.Config().ConnConfig.Host)
	assert.EqualValues(t, 15432, pool.Config().ConnConfig.Port)
	again, err := c.DB(t.Context())
	require.NoError(t, err)
	assert.Same(t, pool, again)

	require.NoError(t, c.Close(t.Context()))
	assert.Nil(t, c.clients.db, "Close releases the pool")
}

// testDSQLEndpoint is the endpoint of a DSQL cluster that does not exist.
const testDSQLEndpoint = "abcdefghijklmnopqrstuvwxyz.dsql.eu-west-1.on.aws"

// useStaticAWSCredentials points the AWS credential chain at fixed keys, so
// that the DSQL tokens are signed without a real account.
func useStaticAWSCredentials(t *testing.T) {
	t.Helper()
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("DATABASE_URL", "")
}

func TestOptions_DSQLEndpoint(t *testing.T) {
	t.Setenv("DSQL_ENDPOINT", "env.dsql.eu-west-1.on.aws")

	assert.Equal(t, "env.dsql.eu-west-1.on.aws", New().clients.dsqlEndpoint, "DSQL_ENDPOINT by default")
	assert.Equal(t, testDSQLEndpoint, New(WithDSQLEndpoint(testDSQLEndpoint)).clients.dsqlEndpoint, "the option wins")
}

func TestDB_OpensADSQLPool(t *testing.T) {
	useStaticAWSCredentials(t)
	t.Setenv("AWS_REGION", testRegion)
	c := New(WithDSQLEndpoint(testDSQLEndpoint))

	pool, err := c.DB(t.Context())
	require.NoError(t, err, "pgxpool connects lazily, so the pool exists without a cluster")
	t.Cleanup(pool.Close)
	cfg := pool.Config()
	assert.Equal(t, testDSQLEndpoint, cfg.ConnConfig.Host)
	assert.Equal(t, "admin", cfg.ConnConfig.User)
	assert.EqualValues(t, 1, cfg.MaxConns, "one connection per invocation at a time")
	assert.Nil(t, cfg.PrepareConn, "DSQL rejects the statement_timeout Postgres gets")
}

func TestDB_DSQLDialsTheTunnel(t *testing.T) {
	useStaticAWSCredentials(t)
	t.Setenv("AWS_REGION", testRegion)
	c := New(WithDSQLEndpoint(testDSQLEndpoint), WithDatabaseHost("localhost", "15432"))

	pool, err := c.DB(t.Context())
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	cfg := pool.Config()
	cc := cfg.ConnConfig.Copy()
	require.NoError(t, cfg.BeforeConnect(t.Context(), cc))
	assert.Equal(t, "localhost", cc.Host)
	assert.EqualValues(t, 15432, cc.Port)
	assert.True(t, strings.HasPrefix(cc.Password, testDSQLEndpoint+"?"), "the token is signed for the endpoint")
}

func TestDB_RefusesTwoDatabases(t *testing.T) { //nolint:paralleltest // New sets the process-wide log and OpenTelemetry state
	c := New(WithDatabaseURL("postgres://u:p@db.example.com:5432/app"), WithDSQLEndpoint(testDSQLEndpoint))

	_, err := c.DB(t.Context())
	require.ErrorIs(t, err, errTwoDatabases)
	assert.Nil(t, c.clients.db)
}

// TestDB_RetriesAFailedDSQLPool covers a DSQL pool that cannot be created
// (here, no region to sign the tokens for): that call fails, and the next one
// tries again.
func TestDB_RetriesAFailedDSQLPool(t *testing.T) {
	useStaticAWSCredentials(t)
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	c := New(WithDSQLEndpoint("db.example.com"))

	_, err := c.DB(t.Context())
	require.Error(t, err)
	assert.Nil(t, c.clients.db)

	t.Setenv("AWS_REGION", testRegion)
	pool, err := c.DB(t.Context())
	require.NoError(t, err)
	t.Cleanup(pool.Close)
}
