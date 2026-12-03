package framework

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/apigatewaymanagementapi"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/smithy-go/tracing"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alessandrolattao/lambda-framework-go/internal/postgres"
)

// EventBridgeClient is the part of *eventbridge.Client handlers use.
// Using an interface allows tests to inject a fake without hitting AWS.
type EventBridgeClient interface {
	PutEvents(ctx context.Context, params *eventbridge.PutEventsInput, optFns ...func(*eventbridge.Options)) (*eventbridge.PutEventsOutput, error)
}

// SFNClient is the part of *sfn.Client handlers use.
// Using an interface allows tests to inject a fake without hitting AWS.
type SFNClient interface {
	StartExecution(ctx context.Context, params *sfn.StartExecutionInput, optFns ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
}

var (
	_ EventBridgeClient = (*eventbridge.Client)(nil)
	_ SFNClient         = (*sfn.Client)(nil)
)

var (
	// errAssembledByHand is what the accessors of a Container assembled by
	// hand answer: it creates nothing behind a test's back.
	errAssembledByHand = errors.New("a Container assembled by hand creates no client: build it with New, and pass a fake with its With option")
	// errNoDatabase is the answer of DB when no database is configured.
	errNoDatabase = errors.New("no database: set WithDatabaseURL or DATABASE_URL for Postgres, WithDSQLEndpoint or DSQL_ENDPOINT for Aurora DSQL")
	// errTwoDatabases is the answer of DB when both databases are configured.
	errTwoDatabases = errors.New("both a Postgres connection string (WithDatabaseURL, DATABASE_URL) and a DSQL endpoint (WithDSQLEndpoint, DSQL_ENDPOINT) are set: a container has one database")
	// errNoWebsocketEndpoint is the answer of Websocket without WS_ENDPOINT.
	errNoWebsocketEndpoint = errors.New("no WebSocket API endpoint: set WS_ENDPOINT")
)

// clients holds what the accessors create on first use. It is a pointer in
// the Container so that copies of the container share it with the original.
//
// A client is created by the first call of its accessor and reused by every
// later one, in this invocation and in the next ones of the execution
// environment. The mutex makes concurrent first calls create it once; a
// creation that fails stores nothing, so the next call tries again. Only the
// accessors a function calls are linked into its binary: a function that
// never asks for S3 does not carry the S3 client.
type clients struct {
	mu sync.Mutex

	awsConfig   *aws.Config
	s3          *s3.Client
	eventBridge EventBridgeClient
	sfn         SFNClient
	dynamo      *dynamodb.Client
	websocket   *apigatewaymanagementapi.Client
	db          *pgxpool.Pool

	databaseURL  string
	dsqlEndpoint string
	dbHost       string
	dbPort       string
}

// lock returns the clients of the container, locked, or errAssembledByHand.
func (c *Container) lock() (*clients, error) {
	if c.clients == nil {
		return nil, errAssembledByHand
	}
	c.clients.mu.Lock()
	return c.clients, nil
}

// AWSConfig returns the default AWS configuration, loaded on the first call
// and shared by every client: the one to build an SDK client the container
// has no accessor for, with c.Tracer.AWSTracerProvider() as its tracer
// provider so that its calls join the trace.
func (c *Container) AWSConfig(ctx context.Context) (aws.Config, error) {
	cl, err := c.lock()
	if err != nil {
		return aws.Config{}, err
	}
	defer cl.mu.Unlock()
	return c.awsConfig(ctx, cl)
}

// awsConfig loads the AWS configuration once; cl is locked.
func (c *Container) awsConfig(ctx context.Context, cl *clients) (aws.Config, error) {
	if cl.awsConfig != nil {
		return *cl.awsConfig, nil
	}
	start := time.Now()
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return aws.Config{}, fmt.Errorf("load the AWS config: %w", err)
	}
	cl.awsConfig = &cfg
	c.logger().InfoContext(ctx, "AWS config loaded", "durationMs", milliseconds(time.Since(start)))
	return cfg, nil
}

// S3 returns the S3 client, created on the first call.
//
// Against an S3-compatible local endpoint (MinIO, LocalStack), set through
// AWS_ENDPOINT_URL_S3 or AWS_ENDPOINT_URL, it addresses buckets path-style,
// since those endpoints cannot resolve bucket subdomains; real S3 gets the
// virtual-hosted style AWS recommends.
func (c *Container) S3(ctx context.Context) (*s3.Client, error) {
	cl, err := c.lock()
	if err != nil {
		return nil, err
	}
	defer cl.mu.Unlock()
	if cl.s3 == nil {
		cfg, err := c.awsConfig(ctx, cl)
		if err != nil {
			return nil, err
		}
		cl.s3 = s3.NewFromConfig(cfg, func(o *s3.Options) {
			o.UsePathStyle = customS3Endpoint()
			o.TracerProvider = c.sdkTracerProvider()
		})
	}
	return cl.s3, nil
}

// EventBridge returns the EventBridge client, created on the first call.
func (c *Container) EventBridge(ctx context.Context) (EventBridgeClient, error) {
	cl, err := c.lock()
	if err != nil {
		return nil, err
	}
	defer cl.mu.Unlock()
	if cl.eventBridge == nil {
		cfg, err := c.awsConfig(ctx, cl)
		if err != nil {
			return nil, err
		}
		cl.eventBridge = eventbridge.NewFromConfig(cfg, func(o *eventbridge.Options) {
			o.TracerProvider = c.sdkTracerProvider()
		})
	}
	return cl.eventBridge, nil
}

// SFN returns the Step Functions client, created on the first call.
func (c *Container) SFN(ctx context.Context) (SFNClient, error) {
	cl, err := c.lock()
	if err != nil {
		return nil, err
	}
	defer cl.mu.Unlock()
	if cl.sfn == nil {
		cfg, err := c.awsConfig(ctx, cl)
		if err != nil {
			return nil, err
		}
		cl.sfn = sfn.NewFromConfig(cfg, func(o *sfn.Options) {
			o.TracerProvider = c.sdkTracerProvider()
		})
	}
	return cl.sfn, nil
}

// Dynamo returns the DynamoDB client, created on the first call.
func (c *Container) Dynamo(ctx context.Context) (*dynamodb.Client, error) {
	cl, err := c.lock()
	if err != nil {
		return nil, err
	}
	defer cl.mu.Unlock()
	if cl.dynamo == nil {
		cfg, err := c.awsConfig(ctx, cl)
		if err != nil {
			return nil, err
		}
		cl.dynamo = dynamodb.NewFromConfig(cfg, func(o *dynamodb.Options) {
			o.TracerProvider = c.sdkTracerProvider()
		})
	}
	return cl.dynamo, nil
}

// Websocket returns the API Gateway Management API client of the WebSocket
// API whose endpoint is in WS_ENDPOINT, created on the first call. Despite the
// AWS service name ("management"), this client only sends messages to and
// closes existing client connections: it doesn't configure the API itself.
func (c *Container) Websocket(ctx context.Context) (*apigatewaymanagementapi.Client, error) {
	cl, err := c.lock()
	if err != nil {
		return nil, err
	}
	defer cl.mu.Unlock()
	if cl.websocket == nil {
		endpoint := os.Getenv("WS_ENDPOINT")
		if endpoint == "" {
			return nil, errNoWebsocketEndpoint
		}
		cfg, err := c.awsConfig(ctx, cl)
		if err != nil {
			return nil, err
		}
		cl.websocket = apigatewaymanagementapi.NewFromConfig(cfg, func(o *apigatewaymanagementapi.Options) {
			o.BaseEndpoint = new(endpoint)
			o.TracerProvider = c.sdkTracerProvider()
		})
	}
	return cl.websocket, nil
}

// DB returns the database pool, opened on the first call: to the Aurora DSQL
// cluster when a DSQL endpoint is set (WithDSQLEndpoint, or DSQL_ENDPOINT), to
// Postgres when a connection string is (WithDatabaseURL, or DATABASE_URL).
// With neither, or with both, it returns an error.
//
// pgxpool connects lazily, so opening the pool reaches no server: a
// connection is made by the first query.
func (c *Container) DB(ctx context.Context) (*pgxpool.Pool, error) {
	cl, err := c.lock()
	if err != nil {
		return nil, err
	}
	defer cl.mu.Unlock()
	if cl.db != nil {
		return cl.db, nil
	}
	start := time.Now()
	var pool *pgxpool.Pool
	switch {
	case cl.dsqlEndpoint != "" && cl.databaseURL != "":
		return nil, errTwoDatabases
	case cl.dsqlEndpoint != "":
		cfg, cfgErr := c.awsConfig(ctx, cl)
		if cfgErr != nil {
			return nil, cfgErr
		}
		pool, err = postgres.ConnectDSQL(ctx, postgres.DSQL{
			Endpoint:    cl.dsqlEndpoint,
			Region:      os.Getenv("AWS_REGION"),
			Credentials: cfg.Credentials,
		}, postgres.WithHost(cl.dbHost, cl.dbPort))
		if err != nil {
			return nil, fmt.Errorf("connect to Aurora DSQL: %w", err)
		}
	case cl.databaseURL != "":
		pool, err = postgres.Connect(ctx, cl.databaseURL, postgres.WithHost(cl.dbHost, cl.dbPort))
		if err != nil {
			return nil, fmt.Errorf("connect to Postgres: %w", err)
		}
	default:
		return nil, errNoDatabase
	}
	cl.db = pool
	c.logger().InfoContext(ctx, "database pool opened", "durationMs", milliseconds(time.Since(start)))
	return pool, nil
}

// closeDB closes the pool, if one was opened.
func (c *Container) closeDB() {
	if c.clients == nil {
		return
	}
	c.clients.mu.Lock()
	defer c.clients.mu.Unlock()
	if c.clients.db != nil {
		c.clients.db.Close()
		c.clients.db = nil
	}
}

// customS3Endpoint reports whether the AWS SDK is pointed at an S3 endpoint
// other than AWS's own, through the variables it reads for that.
func customS3Endpoint() bool {
	return os.Getenv("AWS_ENDPOINT_URL_S3") != "" || os.Getenv("AWS_ENDPOINT_URL") != ""
}

// sdkTracerProvider is the tracer's provider adapted to the AWS SDK, or nil,
// which the SDK reads as no tracing, for a container without a tracer.
func (c *Container) sdkTracerProvider() tracing.TracerProvider {
	if c.Tracer == nil {
		return nil
	}
	return c.Tracer.AWSTracerProvider()
}

// WithDatabaseURL sets the Postgres connection string, in URL
// (postgres://user:pass@host:5432/db?sslmode=require) or keyword/value form.
// Without it New reads DATABASE_URL.
//
// An application deployed with SST reads the linked database resource in its
// main and passes the string here: the password then stays in the encrypted
// bundle SST ships, instead of a plaintext environment variable.
func WithDatabaseURL(url string) Option {
	return func(c *Container) { c.clients.databaseURL = url }
}

// WithDSQLEndpoint sets the endpoint of the Aurora DSQL cluster the pool
// connects to, <cluster id>.dsql.<region>.on.aws, in the region in
// AWS_REGION. Without it New reads DSQL_ENDPOINT.
//
// DSQL has no password: the pool connects as the database user admin with an
// IAM token, which the AWS connector signs for every new connection with the
// function's credentials. The function's role needs dsql:DbConnectAdmin on
// the cluster; an SST link to the cluster grants it.
//
// A container gets one database: a DSQL endpoint together with a Postgres
// connection string (WithDatabaseURL or DATABASE_URL) makes DB fail.
func WithDSQLEndpoint(endpoint string) Option {
	return func(c *Container) { c.clients.dsqlEndpoint = endpoint }
}

// WithDatabaseHost makes the pool DB opens connect to another host and port,
// e.g. to reach the database through a tunnel on localhost from a task or a
// CLI. Postgres keeps the credentials and database name of the connection
// string; DSQL keeps the IAM token and the TLS verification of the endpoint.
// Empty values keep the original ones.
func WithDatabaseHost(host, port string) Option {
	return func(c *Container) { c.clients.dbHost, c.clients.dbPort = host, port }
}

// WithDB makes DB return pool instead of opening one: a test passes the pool
// of its own database.
func WithDB(pool *pgxpool.Pool) Option {
	return func(c *Container) { c.clients.db = pool }
}

// WithS3 makes S3 return client instead of creating one.
func WithS3(client *s3.Client) Option {
	return func(c *Container) { c.clients.s3 = client }
}

// WithEventBridge makes EventBridge return client instead of creating one: a
// test passes a fake that records the events.
func WithEventBridge(client EventBridgeClient) Option {
	return func(c *Container) { c.clients.eventBridge = client }
}

// WithSFN makes SFN return client instead of creating one: a test passes a
// fake.
func WithSFN(client SFNClient) Option {
	return func(c *Container) { c.clients.sfn = client }
}

// WithDynamo makes Dynamo return client instead of creating one: a test
// passes one pointed at DynamoDB Local.
func WithDynamo(client *dynamodb.Client) Option {
	return func(c *Container) { c.clients.dynamo = client }
}

// WithWebsocket makes Websocket return client instead of creating one.
func WithWebsocket(client *apigatewaymanagementapi.Client) Option {
	return func(c *Container) { c.clients.websocket = client }
}
