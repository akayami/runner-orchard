# Contributing

Keep the reusable core independent of a particular organization, cluster or host.
Use synthetic examples. Do not submit personal machine configs, diagnostics,
hardware inventory, private infrastructure names, addresses, credentials or logs.

Run the checks in .github/workflows/pull-request.yml before you push: Go format,
vet and race tests, the Python tests in macos/ and linux/, and shellcheck on
changed shell scripts. The workflow repeats them on GitHub-hosted runners for
every pull request; never add self-hosted runners to it. Compile
ApplePower.swift on macOS when changing native power code; never install a root
service or register a runner as part of an automated unit test. Hardware behavior
requires separate attended qualification, not just mocked tests.

Keep monitoring read-only, bounded and inexpensive. Prefer existing host counters
to high-frequency process scans. Document measured resource use and behavior when
GitHub, the collector or the network is unavailable.

Contributions are provided under the repository's MIT license. Do not copy code
or assets whose license is incompatible or whose provenance is unclear.
