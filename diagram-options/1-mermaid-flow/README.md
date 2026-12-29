# Option 1: Mermaid flow

A native Mermaid flowchart (no images) with a fixed base theme, one blue accent for the hit path, a neutral miss path and a dashed freshness path, numbered 1 to 3.

## Architecture

```mermaid
%%{init: {
  "theme": "base",
  "themeVariables": {
    "fontFamily": "Helvetica Neue, Helvetica, Segoe UI, Arial, sans-serif",
    "fontSize": "15px",
    "primaryColor": "#f5f5f7",
    "primaryTextColor": "#1d1d1f",
    "primaryBorderColor": "#d2d2d7",
    "lineColor": "#8b949e",
    "textColor": "#1d1d1f",
    "edgeLabelBackground": "#f5f5f7",
    "clusterBkg": "#8b949e14",
    "clusterBorder": "#8b949e",
    "titleColor": "#737a84"
  },
  "flowchart": { "curve": "basis", "nodeSpacing": 40, "rankSpacing": 48, "padding": 16, "htmlLabels": true }
}}%%
flowchart TB
  app(["<b>Your application</b><br/>read connection string"])

  subgraph net["Private subnets, no public IP"]
    proxy("<b>valkey-pg proxy</b><br/>Postgres wire protocol")
    valkey[("<b>Valkey</b><br/>Amazon ElastiCache")]
    pg[("<b>PostgreSQL primary</b><br/>RDS, Aurora or self-managed")]
    cdc("<b>Change-stream worker</b><br/>on the proxy host<br/>per-table generations")
  end

  app -- "reads over TLS" --> proxy
  proxy == "① Hit<br/>answered from Valkey" ==> valkey
  proxy -- "② Miss<br/>runs on the primary,<br/>then fills Valkey" --> pg
  pg -. "③ Commit<br/>bumps the table's generation" .-> cdc

  classDef hero fill:#0071e3,stroke:#0071e3,color:#ffffff
  classDef card fill:#f5f5f7,stroke:#d2d2d7,color:#1d1d1f
  class proxy hero
  class app,valkey,pg,cdc card
  linkStyle 0 stroke:#8b949e,stroke-width:1.5px
  linkStyle 1 stroke:#0071e3,stroke-width:3px,color:#0071e3
  linkStyle 2 stroke:#8b949e,stroke-width:1.5px
  linkStyle 3 stroke:#8b949e,stroke-width:1.5px,stroke-dasharray:5 4
```

Writes go to the primary directly or through the proxy unchanged, and are never written into the cache. A commit makes older cached results for that table unreachable within 2 s by default, and if the change stream or Valkey is down, reads go to the primary.
