# Secret watcher scale estimate: CNAS-12802

The watcher previously retained one cache entry for each Secret in the driver
namespace. If there are N `cosi-cred-*` Secrets and S other Secrets, its store
therefore contained N + S entries. With the filter, the estimate is S entries:
at 1,000 and 10,000 accesses, respectively 1,000 and 10,000 workload entries
are avoided. For a fixed set of other Secrets, the incremental retained watcher
cache memory attributable to workload entries is estimated at zero per access.
The unit test checks the store with 1,000 pre-existing workload Secrets.

This is an object-count estimate, not a heap or RSS measurement. The former
bytes per entry depend on Secret sizes, indexes and Go allocation overhead.
Filtering is client-side: lists and relists still transfer and temporarily decode
workload Secrets, and watch events are still received. Transient memory, CPU and
API traffic can therefore increase with access count. This estimate excludes
other driver components and the API server. Measure driver RSS and peak memory,
including reconnection and relisting, on the Supervisor/vBOSS integration tier.
