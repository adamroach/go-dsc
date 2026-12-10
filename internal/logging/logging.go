// Package logging builds dscd's zap logger, and the slog.Logger that the
// public libraries (it100, ...) log through, backed by the same zap core.
package logging

import (
	"fmt"
	"log/slog"

	"github.com/adamroach/go-dsc/protocol"
	"go.uber.org/zap"
	"go.uber.org/zap/exp/zapslog"
	"go.uber.org/zap/zapcore"
)

// New returns a logger writing to stderr in format ("json" or "console") at
// level. The returned AtomicLevel changes the level of the logger, and of
// every slog.Logger from Slog, while running.
func New(level, format string) (*zap.Logger, zap.AtomicLevel, error) {
	lvl, err := zap.ParseAtomicLevel(level)
	if err != nil {
		return nil, lvl, err
	}
	var cfg zap.Config
	switch format {
	case "json":
		cfg = zap.NewProductionConfig()
		cfg.EncoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
	case "console":
		cfg = zap.NewDevelopmentConfig()
		cfg.Development = false
	default:
		return nil, lvl, fmt.Errorf("unknown log format %q", format)
	}
	cfg.Level = lvl
	cfg.Sampling = nil // never drop alarm events
	cfg.DisableStacktrace = true
	l, err := cfg.Build()
	return l, lvl, err
}

// Slog returns a slog.Logger that writes through l.
func Slog(l *zap.Logger) *slog.Logger {
	return slog.New(zapslog.NewHandler(l.Core(), zapslog.WithCaller(false)))
}

// Message returns a zap field for an IT-100 message. Use it rather than
// zap.Any, which would reflect over the struct and print access codes: this
// uses the message's redacting LogValue.
func Message(key string, m protocol.Message) zap.Field {
	lv, ok := m.(slog.LogValuer)
	if !ok {
		return zap.String(key, fmt.Sprint(m))
	}
	return zap.Object(key, slogGroup(lv.LogValue()))
}

type slogGroup slog.Value

func (g slogGroup) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	for _, a := range slog.Value(g).Group() {
		v := a.Value.Resolve()
		switch v.Kind() {
		case slog.KindInt64:
			enc.AddInt64(a.Key, v.Int64())
		case slog.KindBool:
			enc.AddBool(a.Key, v.Bool())
		default:
			enc.AddString(a.Key, v.String())
		}
	}
	return nil
}
