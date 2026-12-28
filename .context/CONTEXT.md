This file is meant to serve as a high-level introduction to the project, with
details in separate markdown files in the same directory. Add files as needed
and ensure all files are kept up to date

Project: go-dsc, a modern Go interface to the DSC IT-100 serial module for DSC PowerSeries alarm panels: reusable
libraries, the `dscd` daemon (dashboard, REST/SSE, gRPC, MQTT, MCP, hooks), the `dsc` client and the `it100sim` simulator.
Module `github.com/adamroach/go-dsc`. Run `make check` before calling work done.

Current topics include:
* [status.md](status.md) - What is done, what was verified on the real panel, and what is still unverified
* [review-findings.md](review-findings.md) - Findings of the 2026-12-27 reviews that are not fixed yet
* [requirements.md](requirements.md) - Goals and design decisions; don't change without the author
* [architecture.md](architecture.md) - Packages, dependency rules, logging and secrets; read before adding a package or dependency
* [development.md](development.md) - Make targets, code generation, testing, the simulator, dev machine traps
* [releasing.md](releasing.md) - How to choose a version and publish a release
* [it100-protocol.md](it100-protocol.md) - The IT-100 protocol: manual errata, traps, and what our panel really sends
* [libraries.md](libraries.md) - Design of `protocol`, `transport`, `it100`, `it100test` and `panel`
* [daemon.md](daemon.md) - dscd's config, event bus, hooks, saved state, logging and systemd unit
* [apis.md](apis.md) - `view` and the servers on it: HTTP/SSE, gRPC and `dsc`, MQTT, MCP; what clients rely on
* [dashboard.md](dashboard.md) - The embedded web dashboard and PWA
* [legacy.md](legacy.md) - The old C++/Perl implementation used as a reference, and its known problems
