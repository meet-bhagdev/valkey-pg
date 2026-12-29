# Option 3: Mermaid architecture-beta, with a flowchart fallback

Keep the diagram as Mermaid text in the README, so it stays editable and diffable, and lean on newer Mermaid features for a cleaner infrastructure look.

GitHub renders Mermaid 12.4.1 today (checked in its viewer bundle), so `architecture-beta` does render there. Its automatic layout puts service labels under each icon and runs vertical edges through them, and it could not place this five-part loop cleanly (see `architecture-beta-light.png`). The block below is the recommended replacement, a classic flowchart with nested subgraphs. `architecture-beta.mmd` is kept as the commented-out alternative.

Replacement for `## Architecture`:

````markdown
## Architecture

```mermaid
flowchart LR
    app["fa:fa-laptop-code Your application"]
    subgraph subnets["Private subnets with no public IP"]
        subgraph host["valkey-pg proxy host"]
            proxy["fa:fa-server Proxy"]
            cdc["fa:fa-stream Change stream worker<br/>per-table generations"]
        end
        valkey[("fa:fa-bolt ElastiCache for Valkey")]
    end
    pg[("fa:fa-database PostgreSQL primary<br/><small>RDS, Aurora or self-managed</small>")]

    app -- "reads over TLS" --> proxy
    proxy <-- "hit answered here, miss fills" --> valkey
    proxy -- "miss runs on the primary" --> pg
    pg -- "logical replication stream" --> cdc
    cdc -- "commit bumps the table's generation" --> proxy
    app -. "writes may go direct" .-> pg
```

<!-- architecture-beta alternative, renders on GitHub but the layout routes edges through labels:
see architecture-beta.mmd
-->

A hit is answered from Valkey with the exact bytes Postgres sent and never touches the primary. A miss runs on the primary and fills Valkey, and a commit bumps the table's generation so older cached results are never read again.
````

Files: `diagram.mmd` (recommended), `architecture-beta.mmd`, `preview-light.png` and `preview-dark.png` (recommended block), `architecture-beta-light.png` and `architecture-beta-dark.png`.
