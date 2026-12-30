// valkey-pg: a Valkey "read replica" for PostgreSQL.
//
//	valkey-pg add      --source <rds-instance-or-aurora-cluster-id>   attach a Valkey replica to RDS or Aurora
//	valkey-pg add      --upstream <host:port> ...   attach one to any other PostgreSQL
//	valkey-pg status   --name <replica>             show endpoint, hit rate, freshness
//	valkey-pg remove   --name <replica>             tear it down and clean the primary
//	valkey-pg serve    ...                          the proxy + CDC process (runs on the replica host)
//	valkey-pg bench    ...                          A/B benchmark: RDS read replica vs Valkey replica
//	valkey-pg dash     ...                          live A/B dashboard
//	valkey-pg version                               print the version
package main

import (
	"fmt"
	"io"
	"os"
)

// version is set at build time with -ldflags "-X main.version=v1.2.3". A
// build without it (go build, make build) is "dev".
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage(os.Stderr, 2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "serve":
		err = cmdServe(args)
	case "add":
		err = cmdAdd(args)
	case "status":
		err = cmdStatus(args)
	case "remove":
		err = cmdRemove(args)
	case "fit":
		err = cmdFit(args)
	case "load":
		err = cmdLoad(args)
	case "bench":
		err = cmdBench(args)
	case "dash":
		err = cmdDash(args)
	case "dbclean":
		err = cmdDBClean(args)
	case "install-ddl-trigger":
		err = cmdDDLTrigger(args)
	case "version", "--version":
		fmt.Println("valkey-pg", version)
	case "-h", "--help", "help":
		usage(os.Stdout, 0)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
		usage(os.Stderr, 2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage(w io.Writer, code int) {
	fmt.Fprintf(w, "valkey-pg %s\n\n", version)
	fmt.Fprintln(w, `usage: valkey-pg <command> [flags]

  add      attach a Valkey read replica to a PostgreSQL primary (RDS, Aurora, or any with --upstream)
  status   show a Valkey replica's endpoint, hit rate and freshness
  remove   delete a Valkey replica and clean up the primary
  fit      estimate how much of a database's read time is cacheable
  serve    run the proxy + change-stream worker (on the replica host)
  load     create and fill the benchmark schemas
  bench    run the A/B benchmark
  dash     serve the live A/B dashboard on localhost
  install-ddl-trigger  install the DDL event trigger as a superuser, so serve can run as a role without it
  version  print the version

run 'valkey-pg <command> -h' for flags`)
	os.Exit(code)
}
