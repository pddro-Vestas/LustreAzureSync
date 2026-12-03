# LustreAzureSync
Lustre to Azure Object Storage synchronisation

## Build

Requires Go 1.25 or later (`go.mod`) and the Lustre client development files (the code uses cgo with `liblustreapi`). The release builds use Go 1.27.4 (see `build/Dockerfile`).

### AlmaLinux 9 / RHEL 9

The Lustre client must already be installed and mounted (see [Azure Managed Lustre client install](https://learn.microsoft.com/azure/azure-managed-lustre/client-install)). The build needs the matching `lustre-client-devel` package from the same Azure Managed Lustre repo.

```bash
# build tools
sudo dnf install -y gcc git tar make

# Lustre development headers and liblustreapi.
# The devel package name embeds the version and must match the installed client,
# e.g. lustre-client-2.15.8_39_g2d32b59 -> lustre-client-2.15.8_39_g2d32b59-devel
LC=$(rpm -qa --qf '%{NAME}\n' 'lustre-client-[0-9]*' | head -1)
echo "installed client package: $LC"
sudo dnf install -y "${LC}-devel"
# (if the repo is missing, see the Microsoft install page above for the amlfs-el9 repo setup)

# Go toolchain
curl -LO https://go.dev/dl/go1.27.4.linux-amd64.tar.gz
sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf go1.27.4.linux-amd64.tar.gz
export PATH=$PATH:/usr/local/go/bin
go version

# build
git clone https://github.com/pddro-Vestas/LustreAzureSync.git
cd LustreAzureSync
./build.sh        # produces ./LustreAzureSync
```

`build.sh` runs `go build` and embeds the version from `git describe`, so build from a git clone rather than a source archive. The first build downloads Go modules, so the VM needs internet (or a Go proxy) access.

The `lustre-client-devel` headers install to `/usr/include/lustre` and `/usr/lib64`, which are on the default compiler search paths, so no `CGO_CFLAGS` or `CGO_LDFLAGS` are needed. If you unpack the devel package elsewhere, set `CGO_CFLAGS="-I<root>/usr/include"` and `CGO_LDFLAGS="-L<root>/usr/lib64"`.

Run the binary on the same host where the Lustre filesystem is mounted, because it reads the MDT changelog. Check the usage with `./LustreAzureSync -h`.
