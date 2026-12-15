# Releases

Each release is the exact images of one CI candidate (`build-images.yml`,
`candidate-<sha>-<run>-<attempt>`) promoted by `promote-release.yml`; see
"Releases" in the README. Pins name the release and the digest:
`ghcr.io/appmana/<image>:<release>[-<platform>]@sha256:<digest>`.
Earlier releases (`v1.4.12-appmana.post.*`, `v1.4.26-appmana.post.*`)
predate this file.

## v1.4.42-appmana.post.1

Source `b2490fecd9a85405081bd5480aae2d9d1c903341`, candidate
`candidate-b2490fecd9a85405081bd5480aae2d9d1c903341-49467551188-1`.
Linux and Windows mount images run weed 4.57
`51eb5ea94141e62187b0b41c22d01ae57dab5c22` (`4.57-appmana.1`) with go-fuse
`7114a9ea6aeb9e6360aa05333f531be36bf36248` (`v2.9.6`). Windows keeps WinFsp
2.1.25156 and DLL `appmana-dll-2.1-066843359`
(SHA256 `082f0cedc800a7ea29f726b9d3116358d20278c0de64f21ccb1c3e14d68c9d9e`).
The node plugin builds against the same weed API.

- Merges upstream `v1.4.42`: live FUSE mount handover and binary replacement
  in the mount service (`Takeover`, `RunWeedReplacement`), per-target mount
  tracking with per-volume and per-target lock ordering, persistent node-plugin
  mount state and orphan mount/cache sweeps across restarts, and bounded
  `logForwarder` + `outputTail` error reporting.
- Mount binary advances to weed `4.57-appmana.1` (`51eb5ea94`) and go-fuse
  `v2.9.6` (`7114a9ea6`), retaining `-cacheMinFreePercent`, asynchronous shared
  disk-cache maintenance, sequential stream recovery, `ChunkReadAt` view scan
  resume, and hedged stalled-replica chunk reads.
- Preserves fork capabilities across Linux and Windows: `setns(2)` in-place
  container bind-mount remounting after mount service restarts, unknown-flag
  probing/filtering (`mountFlags`), stale instance-cache cleanup, quarantine on
  failed unpublish, and Windows HostProcess job-object supervision + WinFsp
  MSI self-installation.

Compatibility: no required flag or cache-format changes; mount and node plugin
roll independently. Existing cached chunks and staged mounts remain usable.

Qualification: image build 49467551188 passed race and native Windows tests;
weed `51eb5ea94` passed storage reliability 49467226366 (including 4-VM fault
gates and isolated Windows WinFsp Git/LFS regressions) and Windows workflow
49467226323. The exact four published candidate images passed fresh-bootstrap
mixed Linux/Windows Kubernetes CSI recovery and VM power-loss crash readback
qualification (stock signed WinFsp + app-local DLL attestation, Git LFS, native
persistence, mixed Linux/Windows I/O, Linux supervisor restart, remount, and
Windows node reboot).

| Image | Digest |
| --- | --- |
| `seaweedfs-csi-driver:v1.4.42-appmana.post.1` | `sha256:cbbf15e48cab31220ac5d93100dec6872285c880d1a154c8afb8a97e3346410a` |
| `seaweedfs-csi-driver:v1.4.42-appmana.post.1-linux-amd64` | `sha256:94927abfc613381be7d49cd7b813e3d0fa95f094165a63444d861ac72623c6a9` |
| `seaweedfs-csi-driver:v1.4.42-appmana.post.1-windows-ltsc2022` | `sha256:5e5f664d84c512556ea9f53a4fc040e5b3ed55e047ff3f42880c5cf18f007e56` |
| `seaweedfs-mount:v1.4.42-appmana.post.1` | `sha256:5c1ce1c0c01f9755ee9e1c4f62d3e3a3079177ccb7bf99797858d0627c6506e9` |
| `seaweedfs-mount:v1.4.42-appmana.post.1-linux-amd64` | `sha256:441f5d30534c93a60375b01fb6013cdc80d421016a9e7dcc44b9fd5f324d84c8` |
| `seaweedfs-mount:v1.4.42-appmana.post.1-windows-ltsc2022` | `sha256:e67c5c1c9ca7a0e8829a0ca217db09b57391b4e7ba4bc29e9728f795c2057ee5` |

## v1.4.34-appmana.post.7

Source `aa3bcc484fdb4fadab7689e30509d9889e3d7bb6`, candidate
`candidate-aa3bcc484fdb4fadab7689e30509d9889e3d7bb6-49370691503-1`.
Linux and Windows mount images run weed 4.51
`5262474617fe0f0814f0ec87ae85af019b668337` (`4.51-appmana.9`) with go-fuse
`ee4fb2f73956e336d851e77993fcb3702e38e62c`. Windows keeps WinFsp 2.1.25156
and DLL `appmana-dll-2.1-066843359`
(SHA256 `082f0cedc800a7ea29f726b9d3116358d20278c0de64f21ccb1c3e14d68c9d9e`).
The node plugin builds against the same weed API.

- Mount binary advances to weed `4.51-appmana.9` (`526247461`): moves free-space
  reserve enforcement directly into the mount chunk cache (`-cacheMinFreePercent`,
  `0–99`, default `0`) so cached writes skip disk admission when free filesystem
  blocks fall below the reserve and background eviction trims down to both the
  cache capacity and the free-space target without a dynamic startup clamp.
- Node plugin passes `-cacheMinFreePercent` directly through to `weed mount`
  when `--cacheMinFreePercent` is non-zero, leaving `wholeCacheCapacityMB` and
  `cacheCapacityMB` unmodified instead of scanning the shared cache directory on
  node startup and mount requests.

Compatibility: no protobuf, required flag or cache-format changes; mount and
node plugin roll independently (deployments enabling `--cacheMinFreePercent`
require both the post.7 node plugin and post.7 mount image). Existing cached
chunks remain usable.

Qualification: image build 49370691503 passed race and native Windows tests;
weed `526247461` passed storage reliability 49369833571 and Windows workflow
49369833390.

| Image | Digest |
| --- | --- |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.7` | `sha256:a071d10062207b7bd3e1f721647a686d9a38c277ae5fb1f051cd6bcc0508149a` |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.7-linux-amd64` | `sha256:55c0c5863f0e3c160df06d4afd32df47c6cd779f5c711d8465825412bbfdf985` |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.7-windows-ltsc2022` | `sha256:21f2b87577b462029d92ce9733b9dc7ec63a2cd4d5d1b15fabbdce7a3b5979fc` |
| `seaweedfs-mount:v1.4.34-appmana.post.7` | `sha256:249b59a1a99dd3d580abd1875d46f60e7e02e3550dcf2c1962ee3b7e22e157f9` |
| `seaweedfs-mount:v1.4.34-appmana.post.7-linux-amd64` | `sha256:52532973726746fc44973b16b703196eeb678d4cba565d11796f1d96d540584c` |
| `seaweedfs-mount:v1.4.34-appmana.post.7-windows-ltsc2022` | `sha256:67447f5423c5e41f46225295036dc58bb33680f5de72e23ee58595261a5ebf00` |

## v1.4.34-appmana.post.6

Source `96f4a256c19a217b4ea783d67907cbc998daba15`, candidate
`candidate-96f4a256c19a217b4ea783d67907cbc998daba15-49357480498-1`.
Linux and Windows mount images run weed 4.51
`25496e9ba86f3c642f9cd2739db1a8d4b87914ea` (`4.51-appmana.8`) with go-fuse
`ee4fb2f73956e336d851e77993fcb3702e38e62c`. Windows keeps WinFsp 2.1.25156
and DLL `appmana-dll-2.1-066843359`
(SHA256 `082f0cedc800a7ea29f726b9d3116358d20278c0de64f21ccb1c3e14d68c9d9e`).
The node plugin builds against the same weed API.

- Node plugin adds `--cacheMinFreePercent` (`0–99`, default `0`): evaluates
  available filesystem capacity (`statfs`) and background-refreshed cache
  directory usage on each mount so `wholeCacheCapacityMB` and `cacheCapacityMB`
  preserve the configured free-space reserve dynamically without a static
  startup wrapper, clamping to a `1024 MiB` active eviction floor when below
  reserve.
- Mount binary advances to weed `4.51-appmana.8` (`25496e9ba`), retaining
  asynchronous shared disk-cache maintenance (`7c9a48c7815d`) and adding W3C
  trace propagation across shared and prefetched chunk reads.

Compatibility: no protobuf, required flag or cache-format changes; mount and
node plugin roll independently (deployments enabling `--cacheMinFreePercent`
require the post.6 node plugin). Existing cached chunks remain usable.

Qualification: image build 49357480498 passed race and native Windows tests;
weed `25496e9ba` passed storage reliability 48629709895 and Windows workflow
48629710017.

| Image | Digest |
| --- | --- |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.6` | `sha256:b45aaec4b0676233c21544f074365331f6c3a1cbfe2b78303f765c1c4310be27` |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.6-linux-amd64` | `sha256:c2bdbae021e95b5d3c79cd321094dde25cf4893ccdd93cbe87f3bb2fef344a10` |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.6-windows-ltsc2022` | `sha256:71c7eddb0b8130c6d65e772574829477ca18741871da9d80f6ef0d574eb8c7ec` |
| `seaweedfs-mount:v1.4.34-appmana.post.6` | `sha256:479693bc3819490a0b41214532ba360994b1fbe9871c2117351f573d0f2ce714` |
| `seaweedfs-mount:v1.4.34-appmana.post.6-linux-amd64` | `sha256:73eb858308b3b95861f6a04e44aad75d337df5478f256182e0467a959ce4a2da` |
| `seaweedfs-mount:v1.4.34-appmana.post.6-windows-ltsc2022` | `sha256:5d6aac091e3cd0391cf1ef40d40f8a48ea80a360ae7dfb59254dfcee3e737c21` |

## v1.4.34-appmana.post.5

Source `181056768d3cf432e99820c63ff987eee0e98cdc`, candidate
`candidate-181056768d3cf432e99820c63ff987eee0e98cdc-42881415825-1`.
Linux and Windows mount images run weed 4.51
`05ee7d564ab5be89a79ae977cb3a7cc571e38340` with go-fuse
`ee4fb2f73956e336d851e77993fcb3702e38e62c`. Windows keeps WinFsp 2.1.25156
and DLL `appmana-dll-2.1-066843359`
(SHA256 `082f0cedc800a7ea29f726b9d3116358d20278c0de64f21ccb1c3e14d68c9d9e`).
The node plugin builds against the same weed API.

Shared disk-cache maintenance runs asynchronously and coalesces requests.
One directory inventory accounts for usage and evicts to a 90% low watermark;
foreground reads no longer scan and sort a full cache on every insertion.
Concurrent writers reserve space, and periodic reconciliation accounts for
other mount processes sharing the directory. Shutdown joins maintenance
without holding the tiered cache lock.

Compatibility: no protobuf, required flag or cache-format changes; mount and
node plugin roll independently. Existing cached chunks remain usable.

Qualification: image build 42881415825 passed race and native Windows tests.
Weed passed Windows workflow 42880953470 and storage reliability 42880965277
with explicit upgrade/rollback baseline
`6564984368e8f3d1bd065df6fbbcf3bce12bb067`. Controlled full-cache native Windows
reads improved from 8–11 MiB/s to 102–117 MiB/s with matching payload hashes.
The exact four published images passed retained-cluster CSI recovery
qualification: Git LFS, native write/persistence, mixed Linux/Windows I/O,
Linux supervisor restart, remount, Windows reboot and sandbox teardown.
The retained cluster used verified offline image imports after fresh-bootstrap
fixture provisioning failures; this is recovery qualification, not a claim of
fresh bootstrap or full native WinFsp conformance.

| Image | Digest |
| --- | --- |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.5-linux-amd64` | `sha256:f53266296014d00993bdc72953995151e421d88e4d9ab31019869773985b803e` |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.5-windows-ltsc2022` | `sha256:0cf147b7ada0d2ce8d53be5ea2c06d62c4b64bb896c58b46d47f3ae2af074fec` |
| `seaweedfs-mount:v1.4.34-appmana.post.5-linux-amd64` | `sha256:95f200923765dcac56c0b6452187c2abe43f2073d6dad13e4af35fc33065f34f` |
| `seaweedfs-mount:v1.4.34-appmana.post.5-windows-ltsc2022` | `sha256:7e50db8f820a94308b1ff16daa7837c3e6b0007b915be48b6d84dd24a18337e4` |

## v1.4.34-appmana.post.4

Source `ddc6149beb1f843fbc08621d2ecf61045a04fa0b`, candidate
`candidate-ddc6149beb1f843fbc08621d2ecf61045a04fa0b-41098081458-1`. Linux and
Windows mount images run weed 4.51 `1e38202609dc8fb39a77f1f72519ac7393efa79d`
(`merge/upstream-4.51`) with go-fuse `ee4fb2f73956e336d851e77993fcb3702e38e62c`;
Windows keeps WinFsp 2.1.25156 and DLL `appmana-dll-2.1-066843359`. The node
plugin builds against the same weed API.

- Windows mounts take the shared mount code of the 4.51 line: NT extended
  attributes are stored as the entry's xattrs (the ones Linux mounts read),
  and `-readOnly` refuses every mutation with EROFS.
- Linux mounts carry upstream 4.51's mount changes merged with the 4.48 fork
  fixes (25 s namespace deadline, 60 s data deadline, bounded write buffer).

Compatibility: no request API or required flag changes; mount and node
plugin roll independently.

Qualification: CI run 41098081458 (race unit tests, native Windows tests);
weed `1e3820260` passed the fork's storage reliability gates (large-disk
regressions, VM fault gates) and the WinFsp build and test workflow.

| Image | Digest |
| --- | --- |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.4-linux-amd64` | `sha256:6c6b2db2ec5b4f6a27e24d5f373d77261206dfff23787eed2ccaefed72bcad55` |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.4-windows-ltsc2022` | `sha256:6787cd3944b4c458cff142ae711f40b6074038695468f4067ad664b63aad08f3` |
| `seaweedfs-mount:v1.4.34-appmana.post.4-linux-amd64` | `sha256:28656047de8158c3620a47c425357661e748bc615d80e3cf3ad07fe5192e1ef0` |
| `seaweedfs-mount:v1.4.34-appmana.post.4-windows-ltsc2022` | `sha256:3c1387cb083ff882088181e0c1fc48332ea999283e58e858f0b5051a5781d840` |

## v1.4.34-appmana.post.3

Source `fdf2deafba2cfe8555f362bea4421019d04c09a3`, candidate
`candidate-fdf2deafba2cfe8555f362bea4421019d04c09a3-40814065645-1`. Linux
mount images run weed 4.48 `4a80f9c984ac47697edcdbcdb49053a2a1660e32` with
go-fuse `ee4fb2f73956e336d851e77993fcb3702e38e62c`; Windows mount images keep
weed `17806ab0557444ce3f03cc62aec5a8768b4e1885` (go-fuse `ee4fb2f` only adds
an option there), WinFsp 2.1.25156 and DLL `appmana-dll-2.1-066843359`.

- Linux mounts answer namespace requests (lookup, attributes, create, rename,
  readdir, xattrs) with EIO after 25 s (`-fuse.metadataRequestTimeout`);
  data, sync and lock requests keep 60 s. An O_CREAT open holds the parent
  directory lock across LOOKUP and CREATE, so two requests each answered just
  inside 60 s could exceed the kernel's 120 s hung task window.
- Node plugin quarantines a publish target that is not mounted but holds
  files: with `--kubeletRootDir` and `--kubeletRootMount` (a mount of the
  whole kubelet root, HostToContainer), unpublish renames it intact into
  `<kubelet root>/seaweedfs-quarantine/<time>-<pod uid>-<pvc>` and succeeds.
  Without both flags, unpublish still fails and keeps the data.

Compatibility: no request API or required flag changes; mount and node
plugin roll independently.

Qualification: CI run 40814065645 (race unit tests, native Windows tests);
the 25 s lookup deadline checked end to end against a frozen local filer
(EIO at 2.00 s with the deadline set to 2 s).

| Image | Digest |
| --- | --- |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.3` | `sha256:8fab7c631fb02cce83aec08a1f85ac747d907563b76a6ec79c0dab09b723002d` |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.3-linux-amd64` | `sha256:1d705a8a04daf2a938388d67e2fd74cda63f5162a4f6f91245f71fe3e93845f3` |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.3-windows-ltsc2022` | `sha256:f4585734626749c9b1fe7b4bf209e9662600dfce2567f7b2c78fce22e0e941c8` |
| `seaweedfs-mount:v1.4.34-appmana.post.3` | `sha256:67d74e14ed568d0c044a155d3aa4d03b18d690f95bcda75fd63fa4d1cd38be9e` |
| `seaweedfs-mount:v1.4.34-appmana.post.3-linux-amd64` | `sha256:5fe5609903f54d1bed0efe99a80ec45ac54279739ec839ca44039415b68213c9` |
| `seaweedfs-mount:v1.4.34-appmana.post.3-windows-ltsc2022` | `sha256:3c7241992b830d3307980a4e1dec0343fa23dbd4bdcc45c514c52ccb6415fa80` |

## v1.4.34-appmana.post.2

Source `73a931aa3eed8f1a13d61d0e062225ee4d3591aa`, candidate
`candidate-73a931aa3eed8f1a13d61d0e062225ee4d3591aa-40558255116-1`. Same
weed 4.48 `17806ab0557444ce3f03cc62aec5a8768b4e1885`, WinFsp 2.1.25156 and
DLL `appmana-dll-2.1-066843359` as post.1. Moves what every deployment had to
add around the driver into the driver:

- Windows mount service installs WinFsp itself before it accepts mounts:
  copies the image's `winfsp.msi` to `%SystemRoot%\Temp`, runs `msiexec /qn
  INSTALLLEVEL=1000 /l*v …`, fails startup on a non-zero exit naming the log,
  and requires the installed version to be 2.1.25156 (refuses any other, never
  upgrades). The `install-winfsp` initContainer is no longer needed.
- Node plugin defaults: `--cacheDir` is `/var/cache/seaweedfs` or
  `C:\var\cache\seaweedfs` (was the temp directory); `--stagingScanDir` is
  kubelet's default `plugins/kubernetes.io/csi` directory (was off). Set
  `--stagingScanDir` where kubelet has another root (k0s); `--stagingScanDir=`
  turns rediscovery off.
- Node plugin creates its CSI endpoint directory.
- The shared chunk cache is always `<cacheDir>/chunks`. A StorageClass or PV
  `sharedChunkCacheDir` is now ignored (logged), and a VolumeAttributesClass
  can no longer set it; a node-level `--mountExtraArgs` value still wins.
- Orphaned cache directories are swept hourly, not only at startup. Kept: the
  shared chunk cache, volumes staged by the plugin, volumes kubelet still has
  a staging directory for, volumes being staged, and caches of mounts that
  answer on their socket. A sweep that would wait for a stage skips the round.
  Replaces a separate cache GC.
- Releases: `promote-release.yml` promotes candidates to these tags.

Compatibility (both DaemonSets roll OnDelete): roll a node's mount pod
before its node plugin. A post.2 mount serves any older node plugin (the
request API and required flags are unchanged). A post.2 node plugin always
sends `-sharedChunkCacheDir`, which post.1's weed defines and which a mount
service from post.1 on drops if its weed did not; a mount service older than
post.1 (for example weed 6a5705033, a2dcf6643, or the Windows image at
`sha256:e13505d9…`) fails every new mount on that flag.

Qualification: CI run 40558255116 (race unit tests; native Windows tests,
including a real install of the pinned MSI through the mount service's
installer on the hosted runner).

| Image | Digest |
| --- | --- |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.2` | `sha256:8a6a4491706bdc16ebb12dd1712c538ff528a08d05a448a971814de90339abe7` |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.2-linux-amd64` | `sha256:149c86db1c5855e68d4c4c255c8cefdd7e04bb8964ae29f00f579fb7eb82d003` |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.2-windows-ltsc2022` | `sha256:23703f86590c246863732295eb2e7cd62f74596acfd0c5a7dde54e2ee6dd4711` |
| `seaweedfs-mount:v1.4.34-appmana.post.2` | `sha256:40f98c7dfdd89ff6dd8e705c4aeee3637767c3b14a420f108c8351dc28c86b5c` |
| `seaweedfs-mount:v1.4.34-appmana.post.2-linux-amd64` | `sha256:894b592f95dc281f83b1fbb5ce5995dd9c2a64f5823f2ac129928f37a5e4791c` |
| `seaweedfs-mount:v1.4.34-appmana.post.2-windows-ltsc2022` | `sha256:9e4041eb351a4d04437fbe261ac90a5f022e9ef86287704e6754841c5457fb68` |

## v1.4.34-appmana.post.1

Source `589aaadabbfa7703d23c8a39cdfaf53ac8a6750b`, candidate
`candidate-589aaadabbfa7703d23c8a39cdfaf53ac8a6750b-40541552404-1`.
Upstream base v1.4.34 (merge of upstream master at `2c85158`). Mount images
run weed 4.48 `17806ab0557444ce3f03cc62aec5a8768b4e1885` (Linux and
Windows); the Windows image ships WinFsp 2.1.25156 and the user-mode DLL
`appmana-dll-2.1-066843359` beside `weed.exe`.

Since `v1.4.26-appmana.post.2`:

- Mount service tolerates node plugin and weed flag skew: drops optional
  flags its weed does not define, fails fast naming a missing required flag,
  and reports an early weed exit at once.
- Shared node chunk cache `<cacheDir>/chunks` kept by every cleanup;
  `wholeCacheCapacityMB`, `sharedChunkCacheDir`, `readerCacheSizeMB` volume
  parameters.
- Health sweep repairs containers left on a dead mount every time (bind of
  the live staging mount, no pod deletion); a mount counts as hung only while
  one probe stays unanswered past weed's request bound.
- Node-wide write buffer cap (`--writeBufferSizeMB`), overridable per volume.
- Cache dirs of staged and served mounts survive node plugin startup; a
  mount's start removes its stale instance caches.
- Windows publishes record where pods mount each volume
  (`-winfspMountRoots`) so absolute symlinks resolve.
- Publish paths of statically provisioned volumes recovered by volume handle.
- Upstream v1.4.32 to v1.4.34: NodeGetVolumeStats, VolumeAttributesClass
  store, per-volume writeback flags, fsGroupPolicy File.

| Image | Digest |
| --- | --- |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.1` | `sha256:49fb1b43dcae792ae418249332d85d8729a5c8a9b2a4874c15aaa75c7ab7728c` |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.1-linux-amd64` | `sha256:29637936a2db4b576e37abb88bb76afd442f8605b2a0197efe6db7aedbc187fc` |
| `seaweedfs-csi-driver:v1.4.34-appmana.post.1-windows-ltsc2022` | `sha256:3caad636282732a44ee4e5cb2f6b319840d3d10556c6341473e22e72b3319a39` |
| `seaweedfs-mount:v1.4.34-appmana.post.1` | `sha256:363401a46bca65ab3851ba9a6f724a7f3d6c708f3bf6b799c647cf5475a6fff1` |
| `seaweedfs-mount:v1.4.34-appmana.post.1-linux-amd64` | `sha256:c6ed7b1f75843d0e0bf566328a1a6d78fff522a69722cf1483d15cc8f476dbe0` |
| `seaweedfs-mount:v1.4.34-appmana.post.1-windows-ltsc2022` | `sha256:ca275e53af04a88292202757979417702ed51219bc2d09f9e4b6314a5df7bc57` |
