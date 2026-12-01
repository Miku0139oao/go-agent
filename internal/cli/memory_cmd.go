package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/memory"
)

func newMemoryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "memory",
		Short: "Inspect curated memory and review staged writes",
	}

	pendingCmd := &cobra.Command{
		Use:   "pending",
		Short: "Show memory writes staged for approval (memory.write_approval)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runMemoryPending(cmd)
		},
	}
	approveCmd := &cobra.Command{
		Use:   "approve <id|all>",
		Short: "Apply staged memory writes",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMemoryApprove(cmd, args[0])
		},
	}
	discardCmd := &cobra.Command{
		Use:   "discard <id|all>",
		Short: "Discard staged memory writes",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMemoryDiscard(cmd, args[0])
		},
	}

	cmd.AddCommand(pendingCmd, approveCmd, discardCmd)
	return cmd
}

// memoryStoreForCmd builds the memory store for the selected home.
func memoryStoreForCmd(cmd *cobra.Command) (*memory.Store, string, error) {
	cfg, paths, err := loadConfigForHome(cmd)
	if err != nil {
		return nil, "", err
	}
	store := memory.New(paths.MemoriesDir, cfg.Memory.MemoryCharLimit, cfg.Memory.UserCharLimit)
	return store, memory.PendingDir(paths.MemoriesDir), nil
}

// pendingMemoryOps loads the staged operations selected by target.
func pendingMemoryOps(dir, target string) ([]memory.PendingOp, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, errors.New("usage: specify a pending id or \"all\"")
	}
	if strings.EqualFold(target, "all") {
		return memory.ListPendingOperations(dir)
	}
	op, err := memory.LoadPendingOperation(dir, target)
	if err != nil {
		return nil, err
	}
	return []memory.PendingOp{op}, nil
}

func runMemoryPending(cmd *cobra.Command) error {
	_, dir, err := memoryStoreForCmd(cmd)
	if err != nil {
		return err
	}
	ops, err := memory.ListPendingOperations(dir)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if len(ops) == 0 {
		fmt.Fprintf(out, "no pending memory changes in %s\n", dir)
		fmt.Fprintln(out, "Enable staging with: go-agent config set memory.write_approval true")
		return nil
	}
	fmt.Fprintf(out, "%d pending memory change(s) in %s\n", len(ops), dir)
	for _, op := range ops {
		fmt.Fprintf(out, "\n%s  %s\n", op.CreatedAt.Local().Format("2006-01-02 15:04:05"), op.ID)
		for _, line := range strings.Split(op.Diff(), "\n") {
			fmt.Fprintf(out, "    %s\n", line)
		}
	}
	fmt.Fprintln(out, "\napprove with: go-agent memory approve <id|all>")
	fmt.Fprintln(out, "discard with: go-agent memory discard <id|all>")
	return nil
}

func runMemoryApprove(cmd *cobra.Command, target string) error {
	store, dir, err := memoryStoreForCmd(cmd)
	if err != nil {
		return err
	}
	ops, err := pendingMemoryOps(dir, target)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	failed := false
	for _, op := range ops {
		if _, err := memory.ApplyPendingOperation(store, dir, op); err != nil {
			failed = true
			fmt.Fprintf(cmd.ErrOrStderr(), "apply %s (%s %s): %v\n", op.ID, op.Target, op.Action, err)
			continue
		}
		fmt.Fprintf(out, "applied %s (%s %s)\n", op.ID, op.Target, op.Action)
	}
	if failed {
		return errors.New("some pending memory changes could not be applied; see the errors above")
	}
	return nil
}

func runMemoryDiscard(cmd *cobra.Command, target string) error {
	_, dir, err := memoryStoreForCmd(cmd)
	if err != nil {
		return err
	}
	ops, err := pendingMemoryOps(dir, target)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	for _, op := range ops {
		if err := memory.RemovePendingOperation(dir, op.ID); err != nil {
			return err
		}
		fmt.Fprintf(out, "discarded %s (%s %s)\n", op.ID, op.Target, op.Action)
	}
	return nil
}
