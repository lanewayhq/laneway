# Grant privileged ports to the Laneway executable

The rootless daemon in [ADR-0003](0003-go-with-embedded-caddy.md) needs ports 80 and 443. Earlier versions lowered the host's unprivileged port threshold to 80 so the permission survived binary replacements. This also let every local process bind ports 80–1023.

On Linux and WSL2, grant the executable `CAP_NET_BIND_SERVICE`. This covers all privileged ports for anyone running that executable. Check the effective and permitted flags before starting the service. If the grant fails, report how to repair it and leave host policy alone. Honour existing Laneway sysctl settings because other applications may now depend on them.

A file capability follows the inode. The release installer stages the verified download on the destination filesystem, restores an existing grant with sudo, verifies it and renames the file into place. This requires sudo during capability-based upgrades. A manual replacement requires another `lane install`. See [#146](https://github.com/lanewayhq/laneway/issues/146).
