# LustreAzureSync
Lustre to Azure Object Storage synchronisation

## Download a prebuilt binary

[`.github/workflows/build.yml`](.github/workflows/build.yml) builds the binary on AlmaLinux 9 (x86_64). It compiles the userspace `liblustreapi` and headers from the upstream [lustre-release](https://github.com/lustre/lustre-release) tag set in `LUSTRE_REF` (currently `v2_17_90`) and links the Go code against them. The result is cached per tag, so only the first run (or a tag change) pays for the Lustre build.

- Every push to `main`, pull request and manual run uploads a `LustreAzureSync-linux-amd64-el9` artifact (Actions tab > run > Artifacts).
- Pushing a tag such as `v1.0.5` also publishes a GitHub Release with `LustreAzureSync-linux-amd64-el9.tar.gz` and its `.sha256`:

```bash
git tag v1.0.5 && git push origin v1.0.5
curl -LO https://github.com/pddro-Vestas/LustreAzureSync/releases/latest/download/LustreAzureSync-linux-amd64-el9.tar.gz
tar -xzf LustreAzureSync-linux-amd64-el9.tar.gz
```

The binary links dynamically to `liblustreapi.so.1`, so the target host needs a Lustre client installed. To build against a different Lustre version, change `LUSTRE_REF` in the workflow (the Go bindings were checked against 2.15.8 and 2.17.90), or build from source as below.

> **Switching back to the Azure Managed Lustre packages:** the workflow originally installed `lustre-client` and `lustre-client-devel` from the Azure Managed Lustre el9 repo instead of building Lustre. That step is kept, commented out, in [`build.yml`](.github/workflows/build.yml) (look for "ALTERNATIVE"). To use it, replace the three source-build steps with it and set `LUSTRE_VERSION` to the version your clients run. It downloads the RPMs by URL because the repo metadata returned HTTP 403 to GitHub-hosted runners.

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

### Lustre client built from source (no Azure Managed Lustre repo)

If the Lustre client was compiled from source (or comes from another vendor/distro) there is no `lustre-client-devel` package to install, and the Azure Managed Lustre repo is not needed. The build only requires `lustre/lustreapi.h` (plus its `lustre/uapi` headers) and `liblustreapi` from that same build, so make sure they were installed along with the client.

```bash
# from your Lustre source tree, the one the running client was built from
./configure --disable-server --enable-client      # add --with-linux=<kernel-build-dir> if you also build the modules
make -j"$(nproc)"
sudo make install                                 # installs headers, liblustreapi and the lfs tools
sudo ldconfig

# verify the build prerequisites are present
ls /usr/include/lustre/lustreapi.h
ls -d /usr/include/linux/lustre /usr/include/lustre/uapi 2>/dev/null   # uapi headers: at least one should exist
ls /usr/lib64/liblustreapi.* 2>/dev/null || ls /usr/lib/liblustreapi.*
```

Then follow the same Go toolchain and `./build.sh` steps as above. Notes:

- Use headers from the same Lustre version as the client that is mounted, otherwise the ioctl and changelog structures may not match the kernel module.
- The compiler and linker only search `/usr/include` and `/usr/lib64` by default. If you installed with a different `--prefix`, or the headers/library ended up elsewhere (for example `/usr/local`), point cgo at them:

  ```bash
  export CGO_CFLAGS="-I/usr/local/include -I/usr/local/include/lustre/uapi"
  export CGO_LDFLAGS="-L/usr/local/lib64"        # or /usr/local/lib
  ./build.sh
  ```

  At runtime, make sure that library directory is known to the loader (`ldconfig`, or `LD_LIBRARY_PATH`).
- On Debian/Ubuntu the library is typically in `/usr/lib` (or `/usr/lib/x86_64-linux-gnu`) and the headers need both `-I/usr/include` and `-I/usr/include/lustre/uapi`, as in [build/Dockerfile](build/Dockerfile).
- If you only unpacked the build into a staging directory (`make install DESTDIR=<root>`), use `CGO_CFLAGS="-I<root>/usr/include -I<root>/usr/include/lustre/uapi"` and `CGO_LDFLAGS="-L<root>/usr/lib64"`.

Run the binary on the same host where the Lustre filesystem is mounted, because it reads the MDT changelog. Check the usage with `./LustreAzureSync -h`.
