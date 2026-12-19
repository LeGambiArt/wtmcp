package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"

	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/profile"
	"github.com/LeGambiArt/wtmcp/internal/transport"
)

// setupProfiles loads profiles.d, validates it, and builds a Resolver.
// Fatal validation errors abort startup (the same way an invalid
// config.yaml does); warnings are logged. When no profiles.d directory
// exists, the returned resolver is unconfigured and filtering is inert.
//
// plugins, when non-nil, is used to check that every plugin key in the
// profiles names a discovered plugin. A misspelled key is only a warning
// (the plugin may simply not be installed), but it must be visible: a
// misspelled deny key never matches, so the deny silently has no effect.
func setupProfiles(cfg *config.Config, workdir string, plugins profile.PluginLister) (*profile.Resolver, error) {
	profilesDir := config.ResolveProfilesDir(cfg, workdir)

	load := config.LoadProfiles
	if cfg.Profiles.Dir != "" {
		load = config.LoadProfilesRequired
	}
	loaded, err := load(profilesDir)
	if err != nil {
		return nil, fmt.Errorf("load profiles: %w", err)
	}

	problems := profile.Validate(loaded, cfg.Profiles.Default)
	if plugins != nil {
		problems = append(problems, profile.ValidatePluginRefs(loaded, plugins)...)
	}
	var fatal bool
	for _, p := range problems {
		prefix := "WARNING"
		if p.Fatal {
			prefix = "ERROR"
			fatal = true
		}
		if p.File != "" {
			log.Printf("profile %s: %s: %s", prefix, p.File, p.Message)
		} else {
			log.Printf("profile %s: %s", prefix, p.Message)
		}
	}
	if fatal {
		return nil, fmt.Errorf("profile configuration invalid (see log); run 'wtmcpctl profile check' for details")
	}

	resolver, err := profile.NewResolver(cfg.Profiles.Default, loaded)
	if err != nil {
		return nil, fmt.Errorf("build profile resolver: %w", err)
	}

	if resolver.Configured() {
		log.Printf("profiles enabled: %d definitions loaded from %s", len(loaded.Definitions), profilesDir)
	}
	return resolver, nil
}

// profileTransportOptions builds the transport options that inject the
// per-connection profile filter, and enforces the client_auth
// requirement for the streamable-http transport.
//
// profileFlag is the stdio --profile value (ignored for HTTP).
func profileTransportOptions(cfg *config.Config, resolver *profile.Resolver, profileFlag string) ([]transport.Option, error) {
	if !resolver.Configured() {
		if profileFlag != "" {
			log.Printf("WARNING: --profile %q ignored: no profiles configured", profileFlag)
		}
		// Shared with 'wtmcpctl profile check'. A misspelled profiles
		// heading on a network transport would otherwise start with
		// every tool exposed.
		if err := profile.CheckUnprofiledTransport(cfg); err != nil {
			return nil, err
		}
		if cfg.Server.Transport == config.TransportStreamableHTTP {
			// Network clients with no profiles is a legitimate setup, but
			// it is also what a misconfigured profiles section looks like,
			// so say so instead of exposing every tool silently.
			log.Printf("WARNING: %s transport started with no profiles configured; "+
				"every client can see and call every tool", config.TransportStreamableHTTP)
		}
		return nil, nil
	}

	// Shared with 'wtmcpctl profile check' so both reject the same configs.
	if err := profile.CheckTransport(cfg.Server); err != nil {
		return nil, err
	}

	if cfg.Server.Transport == config.TransportStreamableHTTP {
		return []transport.Option{
			transport.WithHTTPContextFunc(httpProfileContextFunc(resolver)),
		}, nil
	}

	// stdio: no client identity, so the profile is selected explicitly by
	// the --profile flag, falling back to profiles.default from config.
	filter, err := resolveStdioFilter(resolver, profileFlag)
	if err != nil {
		return nil, err
	}
	if filter == nil {
		// Neither a flag nor a configured default: filtering stays inert
		// (all tools visible), matching the no-profiles-configured behavior.
		log.Printf("profiles configured but no --profile or profiles.default set on stdio transport; all tools visible")
		return nil, nil
	}
	return []transport.Option{
		transport.WithStdioContextFunc(func(ctx context.Context) context.Context {
			return profile.WithFilter(ctx, filter)
		}),
	}, nil
}

// warnForcedStdio tells the operator on w (stderr) when the bare 'wtmcp'
// command, which always runs on stdio, overrides a config.yaml set up for
// streamable-http with profiles while no profile is selected for stdio.
// Stdio has no client identity, so in that case every tool is visible.
// This is allowed (a local MCP client can share the workdir with an HTTP
// deployment), but it must not be silent: the server log goes to a file
// and stdout carries the MCP protocol.
func warnForcedStdio(w io.Writer, configTransport string, resolver *profile.Resolver, profileFlag string) {
	if configTransport != config.TransportStreamableHTTP || !resolver.Configured() ||
		profileFlag != "" || resolver.DefaultProfile() != "" {
		return
	}
	msg := fmt.Sprintf("WARNING: config.yaml sets server.transport: %s with profiles, but 'wtmcp' without "+
		"a subcommand runs on stdio with no profile selected, so every tool is visible. "+
		"Use 'wtmcp serve' for the configured transport, or set profiles.default or --profile "+
		"to restrict this stdio session.", config.TransportStreamableHTTP)
	fmt.Fprintln(w, msg) //nolint:errcheck // best-effort notice on stderr
	log.Print(msg)
}

// resolveStdioFilter selects the tool filter for the stdio transport. The
// --profile flag takes precedence; when it is empty, profiles.default
// (from config, exposed by the resolver) is used as the fallback. An
// explicit flag thus overrides the configured default. It returns
// (nil, nil) when neither is set, meaning filtering stays inert and all
// tools are visible — the same as when no profiles are configured.
func resolveStdioFilter(resolver *profile.Resolver, profileFlag string) (*profile.Filter, error) {
	profileName, source := profileFlag, "--profile"
	if profileName == "" {
		profileName, source = resolver.DefaultProfile(), "profiles.default"
	}
	if profileName == "" {
		return nil, nil
	}
	filter, ok := resolver.FilterByName(profileName)
	if !ok {
		return nil, fmt.Errorf("%s %q is not a defined profile", source, profileName)
	}
	log.Printf("stdio profile: %s (from %s)", profileName, source)
	return filter, nil
}

// httpProfileContextFunc extracts the verified client identity from the
// TLS peer certificate, resolves it to a filter, and stores the filter
// in the request context for the tool filter to consume.
func httpProfileContextFunc(resolver *profile.Resolver) func(context.Context, *http.Request) context.Context {
	return func(ctx context.Context, r *http.Request) context.Context {
		var id profile.Identity
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			id = profile.ExtractIdentity(r.TLS.PeerCertificates[0])
		}
		filter := resolver.FilterFor(id)
		//nolint:gosec // G706: CN comes from a CA-verified client cert and is logged quoted
		log.Printf("profile: CN=%q -> %s", id.CN, profile.FilterName(filter))
		return profile.WithFilter(ctx, filter)
	}
}
