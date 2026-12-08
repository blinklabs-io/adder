# Linux packages

`packages.json` configures the shared Linux package builder. `adder.json` and
`adder-tray.json` are nFPM package definitions. The builder supplies the version,
package revision, architecture, paths, shared-library requirements, and source
timestamp. Debian packages use a Debian 12 build environment; RPM packages use
Rocky Linux 9. Both amd64 and arm64 are built natively.

The `adder` package installs `/usr/bin/adder`, the license, and an example under
`/usr/share/doc/adder/examples/`. The optional `adder-tray` package requires the
matching CLI version and installs `/usr/bin/adder-tray`, an application menu
entry, and an icon. Installing the CLI alone does not install GUI dependencies.

Installation does not create configuration, enable a service, or start either
binary. Launch Adder from the application menu to configure it. The tray retains
its existing user service setup. Before removing the application, run
`systemctl --user stop adder.service` and `systemctl --user disable adder.service`
if you registered its service. Package removal leaves user settings,
logs, and user-created service definitions intact.

Stable tags produce unsigned CI artifacts with checksums and GitHub provenance.
These are publication inputs, not end-user downloads. Final signed packages are
distributed through the APT/YUM repository, separately from GitHub release
tarballs. A package revision starts at `1`; increment it when repackaging an
unchanged upstream version. Published package contents are never replaced.

Supported installation targets are Debian 12/13, Ubuntu 24.04/26.04, Rocky Linux
9/10, and Fedora 44/45. Both architectures must pass package transaction and
desktop startup checks before a release is eligible for repository publication.
