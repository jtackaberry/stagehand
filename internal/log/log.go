package log

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lmittmann/tint"
)

type Level = slog.Level
type Attr = slog.Attr
type Tristate int

type contextKey struct{}

var logContextKey = contextKey{}

var (
	LevelDebug = slog.LevelDebug
	LevelInfo  = slog.LevelInfo
	LevelWarn  = slog.LevelWarn
	LevelError = slog.LevelError

	LevelTrace   slog.Level = LevelDebug - 1
	LevelHTTP    slog.Level = LevelInfo - 1
	LevelFatal   slog.Level = LevelError + 1
	LevelUnknown slog.Level = -999

	Debug = slog.Debug
	Info  = slog.Info
	Warn  = slog.Warn
	Error = slog.Error

	Any      = slog.Any
	String   = slog.String
	Duration = slog.Duration
	Int      = slog.Int

	// levelVar is handed to every handler as its Leveler, so changing the level takes
	// effect immediately without rebuilding anything.
	levelVar = new(slog.LevelVar)

	// mu guards options and the file sink. Handlers capture what they need by value at
	// construction, so logging itself reads none of this.
	mu      sync.Mutex
	options Options

	// The file sink outlives handler rebuilds. Reopening it whenever an unrelated option
	// changes would churn the descriptor for nothing.
	logFile     *os.File
	logFilePath string

	// What the currently installed handlers were built from, so a change that doesn't
	// affect them doesn't provoke a rebuild.
	builtSink sink
	builtFile *os.File
	built     bool

	// traceIDLength is read outside the lock by AddContextInfo, once per traced operation.
	traceIDLength atomic.Int32
)

const (
	Undefined Tristate = iota
	AutoDetect
	Always
	Never

	ansiReset   = "\033[0m"
	ansiFaint   = "\033[2m"
	ansiRed     = "\033[91m"
	ansiRedBold = "\033[91;1m"
	ansiGreen   = "\033[92m"
	ansiYellow  = "\033[93m"
	ansiBlue    = "\033[94m"
	ansiPurple  = "\033[95m"
)

type Options struct {
	Colorize         *Tristate
	Logfmt           *Tristate
	MessageKey       *string
	DisableTimestamp *bool
	TimeFormat       *string
	ColonAfterLevel  *bool
	Goroutine        *bool
	TraceIDLength    *int

	// Level is the threshold below which messages are suppressed.
	Level *Level
	// File is the path of a file to log to in addition to the console. Empty disables file
	// logging. The file is appended to and never rotated, which is the operating
	// environment's job.
	File *string
	// BufferSize is how many of the latest entries are kept in memory, for [Buffered] to
	// read. 0 keeps none.
	BufferSize *int

	isPipe  bool
	noColor bool
	logfmt  bool
}

// sink is the set of presentation choices baked into a single handler when it's built.
// Handlers capture one by value, so reconfiguring logging while other goroutines are
// writing to it doesn't race on package state.
type sink struct {
	noColor          bool
	logfmt           bool
	disableTimestamp bool
	timeFormat       string
	messageKey       string
	colonAfterLevel  bool
	goroutine        bool
}

type LogContextInfo struct {
	TraceID string
	Attrs   []Attr
}

func init() {
	// Ensure uninitialized options are set to defaults.
	_ = SetOptions(Options{})
}

// Option returns the address of a given value. See [SetOptions].
func Option[T any](val T) *T {
	return &val
}

// getOpt takes a pointer to any value and returns it as long as it's not nil.  If it is
// nil, then oldVal is returned instead, and if that's nil then a pointer to the given
// default is returned as a last resort (which wil never be nil).
func getOpt[T any](newVal *T, oldVal *T, def T) *T {
	if newVal != nil {
		return newVal
	}
	if oldVal != nil {
		return oldVal
	}
	return &def
}

// SetOptions receives an Options struct which sets options for logs subsequently
// generated.  All values in the Options struct are pointers, which can be set using
// [Option]. Any option not set will use the existing value and will not be changed.
//
// This is the only way logging is configured: level, console presentation, and the
// optional file sink all arrive through here. An error means the log file couldn't be
// opened, in which case console logging is still configured and usable.
func SetOptions(opts Options) error {
	mu.Lock()
	defer mu.Unlock()

	// Colorization follows stderr, because that's where log lines go. Stdout carries
	// command output and may be redirected independently.
	fi, _ := os.Stderr.Stat()
	opts.isPipe = (fi.Mode() & os.ModeCharDevice) == 0

	switch opts.Colorize = getOpt(opts.Colorize, options.Colorize, AutoDetect); *opts.Colorize {
	case Always:
		opts.noColor = false
	case Never:
		opts.noColor = true
	default:
		opts.noColor = opts.isPipe
	}

	switch opts.Logfmt = getOpt(opts.Logfmt, options.Logfmt, AutoDetect); *opts.Logfmt {
	case Always:
		opts.logfmt = true
	case AutoDetect:
		opts.logfmt = opts.isPipe
	default:
		opts.logfmt = false
	}

	opts.TimeFormat = getOpt(opts.TimeFormat, options.TimeFormat, "2006-01-02T15:04:05.000000")
	opts.MessageKey = getOpt(opts.MessageKey, options.MessageKey, "msg")
	opts.DisableTimestamp = getOpt(opts.DisableTimestamp, options.DisableTimestamp, false)
	opts.ColonAfterLevel = getOpt(opts.ColonAfterLevel, options.ColonAfterLevel, false)
	opts.Goroutine = getOpt(opts.Goroutine, options.Goroutine, false)
	opts.TraceIDLength = getOpt(opts.TraceIDLength, options.TraceIDLength, 8)
	*opts.TraceIDLength = max(1, min(*opts.TraceIDLength, 16))
	opts.Level = getOpt(opts.Level, options.Level, LevelInfo)
	opts.File = getOpt(opts.File, options.File, "")
	opts.BufferSize = getOpt(opts.BufferSize, options.BufferSize, DefaultBufferSize)

	options = opts
	traceIDLength.Store(int32(*opts.TraceIDLength))
	levelVar.Set(*opts.Level)
	// The buffer's handler is the same one whatever its size, so this needs no rebuild.
	buffer.resize(*opts.BufferSize)

	err := reopenFile(*opts.File)

	// Rebuild only when something a handler actually bakes in has changed. The level isn't
	// one of those things, so SetLevel leaves the installed handlers untouched.
	if next := consoleSink(); !built || next != builtSink || logFile != builtFile {
		rebuild()
	}
	return err
}

// consoleSink resolves the current options into the console handler's presentation. Callers
// must hold mu.
func consoleSink() sink {
	return sink{
		noColor:          options.noColor,
		logfmt:           options.logfmt,
		disableTimestamp: *options.DisableTimestamp,
		timeFormat:       *options.TimeFormat,
		messageKey:       *options.MessageKey,
		colonAfterLevel:  *options.ColonAfterLevel,
		goroutine:        *options.Goroutine,
	}
}

// reopenFile reconciles the file sink with the requested path, leaving an already-open file
// alone. Callers must hold mu.
func reopenFile(path string) error {
	if path == logFilePath {
		return nil
	}
	if logFile != nil {
		logFile.Close()
		logFile, logFilePath = nil, ""
	}
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("cannot create log directory: %w", err)
	}
	// Logs can quote configuration values and request details, so they're kept readable
	// only by their owner.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("cannot open log file: %w", err)
	}
	logFile, logFilePath = f, path
	return nil
}

// rebuild constructs the handler chain and installs it. Sinks are reconciled separately and
// survive this, so rebuilding costs nothing but a couple of allocations. Callers must hold
// mu.
func rebuild() {
	console := consoleSink()
	handlers := []slog.Handler{
		tint.NewTextHandler(os.Stderr, tintOptions(console)),
		bufferHandler{},
	}
	if logFile != nil {
		// The file sink is deliberately not configurable: colour codes in a file are
		// noise, and a log file without timestamps is useless no matter what the console
		// is doing.
		handlers = append(handlers, tint.NewTextHandler(logFile, tintOptions(sink{
			noColor:         true,
			timeFormat:      console.timeFormat,
			messageKey:      console.messageKey,
			colonAfterLevel: console.colonAfterLevel,
			goroutine:       console.goroutine,
		})))
	}

	slog.SetDefault(slog.New(slog.NewMultiHandler(handlers...)))
	builtSink, builtFile, built = console, logFile, true
}

// Close releases the file sink. Logging continues to the console afterwards.
func Close() error {
	mu.Lock()
	defer mu.Unlock()
	err := reopenFile("")
	if logFile != builtFile {
		rebuild()
	}
	return err
}

// GetOptions returns the current log options. All pointer values in the Options struct
// will be set -- there will be no nils.
func GetOptions() Options {
	mu.Lock()
	defer mu.Unlock()
	return options
}

// ansi returns the given text with the ANSI encodings to colorize it (per ansiColor), but
// only if the given sink allows colorization.
func (s sink) ansi(text, ansiColor string) string {
	if s.noColor || ansiColor == "" {
		return text
	}
	return ansiColor + text + ansiReset
}

// ansiValue is like ansi but returns a slog.Value instead
func (s sink) ansiValue(text, ansiColor string) slog.Value {
	return slog.StringValue(s.ansi(text, ansiColor))
}

// getLevelColor returns the appropriate ANSI color for the given log level
func getLevelColor(level slog.Level) string {
	switch level {
	case slog.LevelError:
		return ansiRed
	case slog.LevelWarn:
		return ansiYellow
	case slog.LevelInfo:
		return ansiGreen
	case slog.LevelDebug:
		return ansiFaint
	case LevelTrace:
		return ansiBlue
	case LevelFatal:
		return ansiRedBold
	case LevelHTTP:
		return ansiPurple
	default:
		return ""
	}
}

// GetLevel returns the current log level last set by [SetLevel]
func GetLevel() slog.Level {
	return levelVar.Level()
}

// SetLevel sets the threshold log level. Subsequent log lines at or above the given level
// will be displayed, but anything else will be suppressed.
func SetLevel(level slog.Level) {
	// Every handler holds the same Leveler, so this takes effect without rebuilding them,
	// and a level-only change can't fail: the file sink is only touched when its path
	// changes.
	_ = SetOptions(Options{Level: Option(level)})
}

// tintOptions builds the handler options for one sink.
func tintOptions(s sink) *tint.Options {
	return &tint.Options{
		Level:       levelVar,
		NoColor:     s.noColor,
		TimeFormat:  s.timeFormat,
		ReplaceAttr: s.replaceAttr,
	}
}

func (s sink) replaceAttr(groups []string, a slog.Attr) slog.Attr {
	switch a.Key {
	case "err":
		err, ok := a.Value.Any().(error)
		if ok {
			a = tint.Err(err)
		}
	case slog.MessageKey:
		val := a.Value.String()
		if val == "" {
			// Ensures no extra space if message is empty
			a.Key = ""
		} else if s.logfmt {
			if strings.ContainsAny(val, " \n=\"") {
				val = strconv.Quote(val)
			}
			a.Value = slog.StringValue(s.ansi(s.messageKey+"=", ansiFaint) + val)
		}
	case slog.LevelKey:
		// A caller's own attribute can be called "level" too, and only the record's level is
		// a slog.Level. Anything else is left as it is.
		level, ok := a.Value.Any().(slog.Level)
		if !ok {
			return a
		}
		strLevel := GetLevelAsString(level)
		var goid string
		if s.goroutine {
			var buf [64]byte
			n := runtime.Stack(buf[:], false)
			goid = strings.Fields(strings.TrimPrefix(string(buf[:n]), "goroutine "))[0]
		}
		if s.logfmt {
			str := s.ansi("level=", ansiFaint) + strLevel
			if goid != "" {
				str += " " + s.ansi("goid=", ansiFaint) + goid
			}
			a.Value = slog.StringValue(str)
		} else {
			strLevel = strings.ToUpper(strLevel)
			if s.colonAfterLevel {
				strLevel += ":"
			}
			a.Value = s.ansiValue(strLevel, getLevelColor(level))
		}
	case slog.TimeKey:
		// Strip timestamp when using logfmt, on the assumption whatever is consuming the
		// pipe adds its own.
		if s.logfmt || s.disableTimestamp {
			return slog.Attr{}
		}
	}
	return a
}

// GetLevelFromString returns a slog.Level that corresponds to the level name string. The
// level must be lowercase.
func GetLevelFromString(level string) slog.Level {
	switch level {
	case "fatal":
		return LevelFatal
	case "error":
		return LevelError
	case "warn":
		return LevelWarn
	case "http":
		return LevelHTTP
	case "info":
		return LevelInfo
	case "debug":
		return LevelDebug
	case "trace":
		return LevelTrace
	default:
		return LevelUnknown
	}
}

// GetLevelAsString returns a level name string in lowercase given a slog.Level. This
// function is the inverse of [GetLevelFromString].
func GetLevelAsString(level slog.Level) string {
	switch level {
	case LevelFatal:
		return "fatal"
	case LevelError:
		return "error"
	case LevelWarn:
		return "warn"
	case LevelHTTP:
		return "http"
	case LevelInfo:
		return "info"
	case LevelDebug:
		return "debug"
	case LevelTrace:
		return "trace"
	default:
		return "unknown"
	}
}

// SetLevelFromString is like [SetLevel] but the level is specified as a lowercase level
// name string (e.g. "error", "warn", "info", etc.).  If the given level name is not a
// valid level, then the fallback slog.Level is used instead.
func SetLevelFromString(level string, fallback slog.Level) slog.Level {
	parsed := GetLevelFromString(level)
	if parsed == LevelUnknown {
		SetLevel(fallback)
	} else {
		SetLevel(parsed)
	}
	return parsed
}

// AddContextInfo adds a [LogContextInfo] to the given context and returns the new context
// and the created [LogContextInfo]. If trace is true, then a trace id will be randomly
// generated and added to the [LogContextInfo].
func AddContextInfo(ctx context.Context, trace bool) (context.Context, *LogContextInfo) {
	lci := &LogContextInfo{}
	if trace {
		id := fmt.Sprintf("%016x", rand.Uint64())
		lci.TraceID = id[:traceIDLength.Load()]
	}
	ctx = context.WithValue(ctx, logContextKey, lci)
	return ctx, lci
}

// GetContextInfo returns a [LogContextInfo] previously created by [AddContextInfo].  An
// error is returned if the given context does not contain a [LogContextInfo].
func GetContextInfo(ctx context.Context) (*LogContextInfo, error) {
	lci, ok := ctx.Value(logContextKey).(*LogContextInfo)
	if !ok {
		return nil, fmt.Errorf("context is missing logging info")
	}
	return lci, nil
}

// GetTraceID is a convenience function to return the TraceID element from the
// [LogContextInfo] struct previously added by [AddContextInfo]. This could also be
// achieved by calling [GetContextInfo] and accessing the TraceID directly, but a key
// difference is that if the given context has no [LogContextInfo] an empty string is
// returned instead.
func GetTraceID(ctx context.Context) string {
	lci, err := GetContextInfo(ctx)
	if err != nil {
		return ""
	}
	return lci.TraceID
}

// SetTraceID is a convenience function to set or replace the trace id of a
// [LogContextInfo].  If the given context has no LogContextInfo then an error is returned.
func SetTraceID(ctx context.Context, traceID string) error {
	lci, err := GetContextInfo(ctx)
	if err != nil {
		return err
	}
	lci.TraceID = traceID
	return nil
}

// AppendAttrs appends the given attributes to the [LogContextInfo] created by
// [AddContextInfo]. All messages logged via this context will include those attributes.
func AppendAttrs(ctx context.Context, attrs ...Attr) error {
	lci, err := GetContextInfo(ctx)
	if err != nil {
		return err
	}
	lci.Attrs = append(lci.Attrs, attrs...)
	return nil
}

func Append(ctx context.Context, args ...any) {
	attrs := ArgsToAttrs(args)
	if err := AppendAttrs(ctx, attrs...); err != nil {
		Error("log.Append() called with a context that was not passed through AddContextInfo()")
	}
}

// Log logs at the given level using a default background context.  Unlike [slog.Log]
// which always takes a context, this function does not so that it's consistent with the
// other level-specific log functions (like [Warn], [Error], etc.)  Use [LogCtx] instead
// if you have a context.
func Log(level slog.Level, msg string, args ...any) {
	slog.Log(context.Background(), level, msg, args...)
}

// LogAttrs logs attributes at the given level. If the given context was enriched using
// [AddContextInfo] and attributes were added with [AppendAttrs] then those will be
// included in the log message. Similarly, if the context includes a trace id then a
// traceID attribute will be appended at the end.
func LogAttrs(ctx context.Context, level slog.Level, msg string, attrs ...Attr) {
	if lci, err := GetContextInfo(ctx); err == nil {
		attrs = append(attrs, lci.Attrs...)
		if lci.TraceID != "" {
			attrs = append(attrs, String("traceID", lci.TraceID))
		}
	}
	slog.LogAttrs(ctx, level, msg, attrs...)
}

// LogCtx logs using the given context. Unlike [LogAttrs], this function receives
// attributes as pairs of arguments (name and value), but otherwise behaves the same as
// [LogAttrs].
func LogCtx(ctx context.Context, level slog.Level, msg string, args ...any) {
	attrs := ArgsToAttrs(args)
	LogAttrs(ctx, level, msg, attrs...)
}

// Log functions for custom levels
//
// The HTTP level is also custom but logging under that level can be done using middleware
// that's not part of this package.
func Trace(msg string, args ...any) {
	Log(LevelTrace, msg, args...)
}

func Fatal(msg string, args ...any) {
	Log(LevelFatal, msg, args...)
	os.Exit(1)
}

// Context variants
//
// These functions will include attributes added by AppendAttrs(), as well as traceID (if
// enabled in AddContextInfo() or explicitly set by SetTraceID()).
func TraceCtx(ctx context.Context, msg string, args ...any) {
	LogCtx(ctx, LevelTrace, msg, args...)
}

func DebugCtx(ctx context.Context, msg string, args ...any) {
	LogCtx(ctx, LevelDebug, msg, args...)
}

func InfoCtx(ctx context.Context, msg string, args ...any) {
	LogCtx(ctx, LevelInfo, msg, args...)
}

func WarnCtx(ctx context.Context, msg string, args ...any) {
	LogCtx(ctx, LevelWarn, msg, args...)
}

func ErrorCtx(ctx context.Context, msg string, args ...any) {
	LogCtx(ctx, LevelError, msg, args...)
}

func FatalCtx(ctx context.Context, msg string, args ...any) {
	LogCtx(ctx, LevelFatal, msg, args...)
	os.Exit(1)
}

// Format string variants
//
// These are not standard in slog, but are useful for command line tools that need to
// disable more human-readable messages.
func Logf(level slog.Level, format string, args ...any) {
	slog.Log(context.Background(), level, fmt.Sprintf(format, args...))
}

func Tracef(format string, args ...any) {
	Logf(LevelTrace, format, args...)
}

func Debugf(format string, args ...any) {
	slog.Debug(fmt.Sprintf(format, args...))
}

func Infof(format string, args ...any) {
	slog.Info(fmt.Sprintf(format, args...))
}

func Warnf(format string, args ...any) {
	slog.Warn(fmt.Sprintf(format, args...))
}

func Errorf(format string, args ...any) {
	slog.Error(fmt.Sprintf(format, args...))
}

func Fatalf(format string, args ...any) {
	Logf(LevelFatal, format, args...)
	os.Exit(1)
}

// ArgsToAttr takes a multiple-of-2 set of arguments, where the first in the pair is
// the attribute name (which must be a string) and the second in the pair is any value
// that can be interpreted by [slog.AnyValue], and returns a slice of Attrs.
func ArgsToAttrs(args []any) []Attr {
	var attrs []Attr
	for n := 0; n < len(args); n++ {
		switch arg := args[n].(type) {
		case Attr:
			attrs = append(attrs, arg)
		case string:
			if n+1 >= len(args) {
				attrs = append(attrs, Any("!BADKEY", arg))
			} else {
				attrs = append(attrs, Any(arg, args[n+1]))
				n++
			}
		default:
			attrs = append(attrs, Any("!BADKEY", arg))
		}
	}
	return attrs
}

// Request is a convenience function that attaches custom attributes (whose args are
// expressed in pairs of name and value) to the given http.Request object.  The
// context for the http.Request must have generated via [AddContextInfo].
// [HTTPHandlerFunc] middleware.
func Request(r *http.Request, args ...any) {
	attrs := ArgsToAttrs(args)
	if err := AppendAttrs(r.Context(), attrs...); err != nil {
		Error("log.Request() called with http.Request whose context was not passed through AddContextInfo()")
	}
}
