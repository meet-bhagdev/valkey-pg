# Option 2: Mermaid sequence diagram

A native GitHub Mermaid sequence diagram that walks through a miss, a hit, and a commit followed by a refill in numbered order, so an engineer can see the exact order of events.

## Replacement for the README Architecture section

````markdown
## Architecture

```mermaid
%%{init: {"fontFamily": "BlinkMacSystemFont, Segoe UI, Helvetica Neue, Helvetica, Arial", "themeVariables": {"fontFamily": "BlinkMacSystemFont, Segoe UI, Helvetica Neue, Helvetica, Arial", "actorBkg": "rgba(127,127,127,0.08)", "actorBorder": "rgba(127,127,127,0.45)", "actorLineColor": "rgba(127,127,127,0.45)", "signalColor": "#0a7cff", "sequenceNumberColor": "#ffffff", "noteBkgColor": "rgba(10,124,255,0.10)", "noteBorderColor": "rgba(10,124,255,0.45)"}, "sequence": {"mirrorActors": false, "width": 110, "actorMargin": 24, "messageMargin": 26, "boxMargin": 8, "noteMargin": 8, "diagramMarginX": 4, "diagramMarginY": 4, "useMaxWidth": true}}}%%
sequenceDiagram
    autonumber
    participant App
    participant P as valkey-pg<br/>proxy, change stream
    participant V as Valkey<br/>Amazon ElastiCache
    participant PG as PostgreSQL primary<br/>RDS, Aurora or<br/>self-managed

    rect rgba(127,127,127,0.07)
        Note over App,PG: First read misses and fills Valkey
        App->>P: SELECT * FROM orders
        P->>V: GET key (orders gen 7)
        V-->>P: miss
        P->>PG: run the SELECT
        Note over P,PG: concurrent misses for this key share one run
        PG-->>P: rows
        P-->>App: rows
        P->>V: SET key, exact bytes
    end

    rect rgba(127,127,127,0.07)
        Note over App,PG: Repeat read is answered from Valkey, primary not touched
        App->>P: same SELECT
        P->>V: GET key (orders gen 7)
        V-->>P: hit, exact bytes
        P-->>App: rows
    end

    rect rgba(127,127,127,0.07)
        Note over App,PG: A commit bumps the table's generation, the next read refills
        App->>PG: UPDATE orders, COMMIT (direct or through valkey-pg)
        PG->>P: change stream, commit on orders
        Note over P,PG: orders gen 7 to 8, so gen 7 entries are never read again<br/>by default the bump lands within 2 s of the commit
        App->>P: same SELECT
        P->>V: GET key (orders gen 8)
        V-->>P: miss
        P->>PG: run the SELECT
        PG-->>P: new rows
        P-->>App: new rows
        P->>V: SET key, exact bytes
    end
```

valkey-pg and Valkey run in private subnets next to the primary, and writes are never stored in the cache. If the change stream or Valkey is unavailable, reads go to the primary.
````

Previews at 830 px: `preview-light.png` (GitHub light) and `preview-dark.png` (GitHub dark). Source: `diagram.mmd`.
