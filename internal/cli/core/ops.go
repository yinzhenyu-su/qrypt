package core

import (
	"context"
	"encoding/json"
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"
	cliruntime "github.com/yinzhenyu/qrypt/internal/cli/runtime"
	"github.com/yinzhenyu/qrypt/pkg/control"
)

type opsFlags struct {
	state string
	limit int
	json  bool
}

func newOpsCommand(rt cliruntime.Runtime) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ops",
		Short: "Inspect durable write operations",
		Long: `Inspect and reconcile the durable records the resident Core keeps for
write operations. The records make retries idempotent and tell an interrupted
write that needs reconciliation apart from one that can be retried.

Reconciliation never replays a remote write: it re-checks each pending record
against the current filesystem and only settles the ones it can verify.`,
		Example: `  qrypt core ops list
  qrypt core ops list --state pending
  qrypt core ops show <operation-id>
  qrypt core ops reconcile
  qrypt core ops reconcile --apply`,
		Args: cliruntime.CommandGroupArgs(rt, nil),
		RunE: cliruntime.ShowHelp,
	}
	rt.WithPersistentConfigFlag(cmd)
	cmd.AddCommand(newOpsListCommand(rt))
	cmd.AddCommand(newOpsShowCommand(rt))
	cmd.AddCommand(newOpsReconcileCommand(rt))
	return cmd
}

func newOpsListCommand(rt cliruntime.Runtime) *cobra.Command {
	flags := opsFlags{limit: 50}
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List durable write operations",
		Long: `List durable write operation records. --state pending filters to records
that still need recovery or reconciliation; the default lists all retained
records.`,
		Example: `  qrypt core ops list
  qrypt core ops list --state pending --json`,
		Args: cliruntime.NoArgs(rt),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runOpsList(rt, cmd, flags)
		},
	}
	cmd.Flags().StringVar(&flags.state, "state", "", "filter by state (intent, started, completed, absent, reconciliation_required, pending)")
	cmd.Flags().IntVar(&flags.limit, "limit", 50, "maximum number of records to print")
	cmd.Flags().BoolVar(&flags.json, "json", false, "print machine-readable JSON")
	return cmd
}

func newOpsShowCommand(rt cliruntime.Runtime) *cobra.Command {
	flags := opsFlags{}
	cmd := &cobra.Command{
		Use:   "show <operation-id>",
		Short: "Show one durable write operation",
		Long:  `Show one durable write operation record, including its state, intent and recorded result.`,
		Example: `  qrypt core ops show 7f5c12d4e3a9b0c1
  qrypt core ops show 7f5c12d4e3a9b0c1 --json`,
		Args: cliruntime.RangeArgs(rt, 1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runOpsShow(rt, cmd, flags, args[0])
		},
	}
	flags.limit = 1
	cmd.Flags().BoolVar(&flags.json, "json", false, "print machine-readable JSON")
	return cmd
}

func runOpsList(rt cliruntime.Runtime, cmd *cobra.Command, flags opsFlags) error {
	client, err := opsClient(cmd.Context(), rt, cmd)
	if err != nil {
		return err
	}
	result, err := client.OperationsList(cmd.Context(), flags.state, flags.limit)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if flags.json {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	}
	if len(result.Operations) == 0 {
		_, err := fmt.Fprintln(out, "no operations")
		return err
	}
	writer := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(writer, "ID\tSTATE\tKIND\tPATH")
	for _, view := range result.Operations {
		fmt.Fprintf(writer, "%s\t%s\t%s\t%s\n", view.OperationID, view.State, view.Kind, view.Path)
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	if result.Pending > 0 {
		fmt.Fprintf(out, "\n%d operation(s) still need recovery or reconciliation\n", result.Pending)
	}
	return nil
}

func runOpsShow(rt cliruntime.Runtime, cmd *cobra.Command, flags opsFlags, id string) error {
	client, err := opsClient(cmd.Context(), rt, cmd)
	if err != nil {
		return err
	}
	view, err := client.OperationGet(cmd.Context(), id)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if flags.json {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(view)
	}
	fmt.Fprintf(out, "operation: %s\n", view.OperationID)
	fmt.Fprintf(out, "state: %s\n", view.State)
	fmt.Fprintf(out, "kind: %s\n", view.Kind)
	if view.Mount != "" {
		fmt.Fprintf(out, "mount: %s\n", view.Mount)
	}
	if view.Path != "" {
		fmt.Fprintf(out, "path: %s\n", view.Path)
	}
	fmt.Fprintf(out, "created_at: %s\n", view.CreatedAt.Format("2006-01-02T15:04:05Z07:00"))
	if view.AttemptStarted {
		fmt.Fprintf(out, "attempt_started: true\n")
	}
	if !view.CompletedAt.IsZero() {
		fmt.Fprintf(out, "completed_at: %s\n", view.CompletedAt.Format("2006-01-02T15:04:05Z07:00"))
	}
	if view.Error != nil {
		fmt.Fprintf(out, "error: %s: %s\n", view.Error.Code, view.Error.Message)
	}
	if view.Result != nil {
		fmt.Fprintf(out, "result: %s (http %d)\n", view.Result.Status, view.Result.HTTPStatus)
	}
	return nil
}

func opsClient(ctx context.Context, rt cliruntime.Runtime, cmd *cobra.Command) (*control.Client, error) {
	state, err := rt.CommandConfig(cmd)
	if err != nil {
		return nil, err
	}
	if state.Cfg == nil {
		return nil, rt.ConfigNotFoundError()
	}
	return EnsureClient(ctx, rt, state)
}

type opsReconcileFlags struct {
	apply  bool
	forget []string
	reason string
	json   bool
}

func newOpsReconcileCommand(rt cliruntime.Runtime) *cobra.Command {
	flags := opsReconcileFlags{}
	cmd := &cobra.Command{
		Use:   "reconcile",
		Short: "Re-check pending operations without rewriting the remote",
		Long: `Re-check pending write operations and report what each one would settle to.
This is a dry run unless --apply is given.

Reconciliation never executes a remote write. It settles records whose
postcondition is verified (applied), records that provably never reached the
remote (absent), and leaves anything unobservable as reconciliation_required
for an operator. --forget abandons a reconciliation_required record explicitly
and requires --apply; the abandoned record stays visible and is never replayed.`,
		Example: `  qrypt core ops reconcile
  qrypt core ops reconcile --json
  qrypt core ops reconcile --apply
  qrypt core ops reconcile --apply --forget <operation-id> --reason "checked manually"`,
		Args: cliruntime.NoArgs(rt),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runOpsReconcile(rt, cmd, flags)
		},
	}
	cmd.Flags().BoolVar(&flags.apply, "apply", false, "settle verified records instead of only reporting")
	cmd.Flags().StringArrayVar(&flags.forget, "forget", nil, "abandon a reconciliation_required operation ID (repeatable; requires --apply)")
	cmd.Flags().StringVar(&flags.reason, "reason", "", "operator note stored on forgotten records")
	cmd.Flags().BoolVar(&flags.json, "json", false, "print machine-readable JSON")
	return cmd
}

func runOpsReconcile(rt cliruntime.Runtime, cmd *cobra.Command, flags opsReconcileFlags) error {
	client, err := opsClient(cmd.Context(), rt, cmd)
	if err != nil {
		return err
	}
	report, err := client.ReconcileOperations(cmd.Context(), control.ReconcileRequest{
		Apply:  flags.apply,
		Forget: flags.forget,
		Reason: flags.reason,
	})
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if flags.json {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	if len(report.Entries) == 0 {
		_, err := fmt.Fprintln(out, "nothing to reconcile")
		return err
	}
	writer := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(writer, "ID\tKIND\tSTATE\tOUTCOME")
	for _, entry := range report.Entries {
		fmt.Fprintf(writer, "%s\t%s\t%s\t%s\n", entry.OperationID, entry.Kind, entry.State, entry.Outcome)
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(out, "\napplied: %d\tforgotten: %d\tunresolved: %d\n", report.Applied, report.Forgotten, report.Unresolved)
	if report.DryRun {
		fmt.Fprintln(out, "dry run: no records were changed; pass --apply to settle verified records")
	}
	return nil
}
