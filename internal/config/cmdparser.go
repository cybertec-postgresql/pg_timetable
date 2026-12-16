package config

import (
	"io"
	"os"

	flags "github.com/jessevdk/go-flags"
)

// LoggingOpts specifies the logging configuration
type LoggingOpts struct {
	LogLevel      string `long:"log-level" mapstructure:"log-level" description:"Verbosity level for stdout and log file" choice:"debug" choice:"info" choice:"error" default:"info"`
	LogDBLevel    string `long:"log-database-level" mapstructure:"log-database-level" description:"Verbosity level for database storing" choice:"debug" choice:"info" choice:"error" choice:"none" default:"info"`
	LogFile       string `long:"log-file" mapstructure:"log-file" description:"File name to store logs"`
	LogFileFormat string `long:"log-file-format" mapstructure:"log-file-format" description:"Format of file logs" choice:"json" choice:"text" default:"json"`
	LogFileRotate bool   `long:"log-file-rotate" mapstructure:"log-file-rotate" description:"Rotate log files"`
	LogFileSize   int    `long:"log-file-size" mapstructure:"log-file-size" description:"Maximum size in MB of the log file before it gets rotated" default:"100"`
	LogFileAge    int    `long:"log-file-age" mapstructure:"log-file-age" description:"Number of days to retain old log files, 0 means forever" default:"0"`
	LogFileNumber int    `long:"log-file-number" mapstructure:"log-file-number" description:"Maximum number of old log files to retain, 0 to retain all" default:"0"`
}

// StartOpts specifies the application startup options
type StartOpts struct {
	File     []string `short:"f" long:"file" description:"SQL script or YAML chain definition file to execute during startup"`
	Replace  bool     `long:"replace" description:"Replace existing chains when loading YAML files"`
	Validate bool     `long:"validate" description:"Only validate YAML file without importing chains"`
	Init     bool     `long:"init" description:"Initialize database schema to the latest version and exit. Can be used with --upgrade"`
	Upgrade  bool     `long:"upgrade" description:"Upgrade database to the latest version"`
	Debug    bool     `long:"debug" description:"Run in debug mode. Only asynchronous chains will be executed"`
}

// ResourceOpts specifies the maximum resources available to application
type ResourceOpts struct {
	CronWorkers     int `long:"cron-workers" mapstructure:"cron-workers" description:"Number of parallel workers for scheduled chains" default:"16"`
	IntervalWorkers int `long:"interval-workers" mapstructure:"interval-workers" description:"Number of parallel workers for interval chains" default:"16"`
	ChainTimeout    int `long:"chain-timeout" mapstructure:"chain-timeout" description:"Abort any chain that takes more than the specified number of milliseconds"`
	TaskTimeout     int `long:"task-timeout" mapstructure:"task-timeout" description:"Abort any task within a chain that takes more than the specified number of milliseconds"`
	ShutdownTimeout int `long:"shutdown-timeout" mapstructure:"shutdown-timeout" description:"Number of seconds to wait for running chains to finish on termination, 0 aborts them immediately" env:"PGTT_SHUTDOWNTIMEOUT" default:"0"`
}

// RestAPIOpts fot internal web server impleenting REST API
type RestAPIOpts struct {
	Port int `long:"rest-port" mapstructure:"rest-port" description:"REST API port" env:"PGTT_RESTPORT" default:"0"`
}

// ServiceOpts specifies Windows service management options
type ServiceOpts struct {
	Service         string `long:"service" mapstructure:"service" description:"Manage the Windows service and exit" choice:"install" choice:"uninstall" choice:"start" choice:"stop" choice:"restart" choice:"status"`
	ServiceName     string `long:"service-name" mapstructure:"service-name" description:"Windows service name used by --service operations" default:"pg_timetable"`
	ServiceUser     string `long:"service-user" mapstructure:"service-user" description:"Windows account to run the service under (DOMAIN\\user or .\\user), default: LocalSystem" env:"PGTT_SERVICEUSER"`
	ServicePassword string `long:"service-password" mapstructure:"service-password" description:"Password for the service account" env:"PGTT_SERVICEPASSWORD"`
}

// OTelOpts specifies OpenTelemetry configuration
type OTelOpts struct {
	Endpoint        string            `long:"otel-endpoint" mapstructure:"otel-endpoint" description:"OTLP exporter endpoint URL (grpc://, http://, https://)"`
	Traces          bool              `long:"otel-traces" mapstructure:"otel-traces" description:"Enable OpenTelemetry distributed tracing"`
	Metrics         bool              `long:"otel-metrics" mapstructure:"otel-metrics" description:"Enable OpenTelemetry metrics export"`
	ServiceName     string            `long:"otel-service-name" mapstructure:"otel-service-name" description:"OTel service.name resource attribute" default:"pg_timetable"`
	Headers         map[string]string `long:"otel-headers" mapstructure:"otel-headers" description:"Custom HTTP headers for OTLP export" no-flag:"true"`
	Insecure        bool              `long:"otel-insecure" mapstructure:"otel-insecure" description:"Disable TLS for OTLP connection (dev/test only)"`
	SampleRatio     float64           `long:"otel-sample-ratio" mapstructure:"otel-sample-ratio" description:"Trace sampling ratio 0.0-1.0" default:"1.0"`
	MetricPeriod    int               `long:"otel-metric-period" mapstructure:"otel-metric-period" description:"Metrics export interval in seconds" default:"30"`
	ShutdownTimeout int               `long:"otel-shutdown-timeout" mapstructure:"otel-shutdown-timeout" description:"OTel provider flush timeout in seconds on shutdown" default:"5"`
}

// CmdOptions holds command line options passed
type CmdOptions struct {
	ClientName          string       `short:"c" long:"clientname" description:"Unique name for application instance" env:"PGTT_CLIENTNAME"`
	Config              string       `long:"config" description:"YAML configuration file"`
	ConnStr             string       `long:"connstr" description:"Connection string" env:"PGTT_CONNSTR"`
	Service             ServiceOpts  `group:"Service" mapstructure:"Service"`
	Logging             LoggingOpts  `group:"Logging" mapstructure:"Logging"`
	Start               StartOpts    `group:"Start" mapstructure:"Start"`
	Resource            ResourceOpts `group:"Resource" mapstructure:"Resource"`
	RESTApi             RestAPIOpts  `group:"REST" mapstructure:"REST"`
	OTel                OTelOpts     `group:"OTel" mapstructure:"OTel"`
	NoProgramTasks      bool         `long:"no-program-tasks" mapstructure:"no-program-tasks" description:"Disable executing of PROGRAM tasks" env:"PGTT_NOPROGRAMTASKS"`
	SecretEncryptionKey string       `long:"secret-key" mapstructure:"secret-key" description:"Symmetric key used to decrypt timetable.secret values" env:"PGTT_SECRET_KEY"`
	NoHelpMessage       bool         `long:"no-help" mapstructure:"no-help" hidden:"system use"`
	Version             bool         `short:"v" long:"version" mapstructure:"version" description:"Output detailed version information" env:"PGTT_VERSION"`
}

// Verbose returns true if the debug log is enabled
func (c CmdOptions) Verbose() bool {
	return c.Logging.LogLevel == "debug"
}

// VersionOnly returns true if the `--version` is the only argument
func (c CmdOptions) VersionOnly() bool {
	return len(os.Args) == 2 && c.Version
}

// NewCmdOptions returns a new instance of CmdOptions with default values
func NewCmdOptions(args ...string) *CmdOptions {
	cmdOpts := new(CmdOptions)
	_, _ = flags.NewParser(cmdOpts, flags.PrintErrors).ParseArgs(args)
	return cmdOpts
}

var nonOptionArgs []string

// Parse will parse command line arguments and initialize pgengine
func Parse(writer io.Writer) (*flags.Parser, error) {
	cmdOpts := new(CmdOptions)
	parser := flags.NewParser(cmdOpts, flags.PrintErrors)
	var err error
	if nonOptionArgs, err = parser.Parse(); err != nil {
		if !flags.WroteHelp(err) && !cmdOpts.NoHelpMessage {
			parser.WriteHelp(writer)
			return nil, err
		}
	}
	for _, f := range cmdOpts.Start.File {
		if _, err := os.Stat(f); os.IsNotExist(err) {
			return nil, err
		}
	}
	//non-option arguments
	if len(nonOptionArgs) > 0 && cmdOpts.ConnStr == "" {
		cmdOpts.ConnStr = nonOptionArgs[0]
	}
	return parser, nil
}
