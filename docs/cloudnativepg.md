# The PostgreSQL pin store under CloudNativePG

[CloudNativePG](https://cloudnative-pg.io/) runs a PostgreSQL cluster in
Kubernetes and promotes a replica when the primary pod is lost. It was tried with
CloudNativePG 1.31.0 and PostgreSQL 18 in kind, three runs ([results](#what-was-measured)).

## What to set
- **Synchronous replication.** The same reason as for [Patroni](patroni.md): walpin
  trusts that a promoted standby has the last pins. In the `Cluster`:
  `spec.postgresql.synchronous: {method: any, number: 1, dataDurability: preferred}`.
  `preferred` carries on with an asynchronous standby if the synchronous one is gone
  (the tested setting); `required` blocks writes instead and keeps the guarantee.
- **At least two instances**, three to keep a synchronous standby after one is lost.
- **The store address.** Inside the cluster, the `<cluster>-rw` service always points
  at the primary: use host `pins-rw.NAMESPACE` on port 5432, taking
  the user and password from the cluster's secret (`pins-app` or `pins-superuser`). The
  walpin proxy and runner can be pods in the same namespace. Outside the cluster,
  expose the primary yourself (a NodePort or load balancer selecting
  `cnpg.io/instanceRole: primary`) and list every node address in the string with
  `target_session_attrs=read-write`, as in the test.
- **The walpin settings** are the same as for any store: see the
  [runbook](runbook-failover.md) for `-begin-wait` and `-lease-ttl`.

A `Cluster` that does what the test used is in loadlab (`targets/walpin-cnpg`), which is outside this repository.

## What to expect
Deleting the primary pod was followed by a new primary in **3.4 to 4.3 seconds**,
much faster than Patroni's 30 s `ttl`, because the operator watches the pod. The proxy
retried for `-begin-wait` and carried on.

## What was measured
One machine: kind with one control-plane and three worker nodes, three instances
(one synchronous standby), blue and green on a second machine, 16 clients over four
tenants with every read checked, 90 s per run, the primary pod force-deleted 15 s in.

| Run | Kill to new primary | Writes committed | Writes failed | Reads failed | Stale reads | Proxy starts |
|---|---|---|---|---|---|---|
| 1 | 3.5 s | 14,804 | 2 | 14 | 0 | 1 |
| 2 | 3.4 s | 14,654 | 2 | 14 | 0 | 1 |
| 3 | 4.3 s | 14,780 | 0 | 16 | 0 | 1 |

Every acknowledged write was on blue afterwards. "Kill to new primary" is when the
cluster status named a new primary; the time until the address served it was not
measured separately.

## More cases
Same load and checks, 0 stale reads and one proxy start in every run, every
acknowledged write on blue afterwards:

| Case | Runs | Kill to new primary | Failed writes | Failed reads |
|---|---|---|---|---|
| `dataDurability: required`, pod deleted | 2 | 3.5, 3.4 s | 4, 1 | 12, 15 |
| The proxy and load in a pod, store `pins-rw`, pod deleted | 2 | 3.4, 3.4 s | 0, 1 | 15, 15 |
| PostgreSQL 19.0, pod deleted (see below) | 2 | 3.4, 3.3 s | 3, 0 | 13, 16 |
| **A node lost** (its container killed), `preferred` | 4 | **394**, 75, 68, 67 s | 80, 80, 72, 80 | 179, 160, 149, 144 |
| A node lost, `required` | 1 | 64 s | 73 | 151 |

A lost node is a different case: Kubernetes needs about a minute to see it, so writes
stop for **65 to 75 s** and the proxy fails sessions that wait longer than
`-begin-wait`. The first node loss on a new cluster took 394 s; three later ones did not,
and no cause was found. Plan for minutes, not seconds, when a machine dies; a lower
pod-eviction timeout helps and was not tried. The load in these runs ran only 15 s
after the promotion, so they show the outage, not the recovery under load.

CloudNativePG publishes no PostgreSQL 19 image. The PostgreSQL 19.0 run used the official
`postgres:19` image with the postgres user changed to uid 26 and tag `19.0` (CloudNativePG
rejects other tags). It worked in these runs; it is not a supported image.

## Not tested
A planned switchover; a lagging replica; storage slower than local disk; losing two
instances; a `required` cluster whose synchronous standby is lost (writes should block);
CloudNativePG versions other than 1.31.0. Rig, results and the failed first attempts
are in loadlab, outside this repository.
