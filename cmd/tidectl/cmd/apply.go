package cmd

import (
	"fmt"
	"io"
	"net/http"

	"github.com/spf13/cobra"
)

var applyAll bool

var applyCmd = &cobra.Command{
	Use:   "apply APP",
	Short: "Apply a pending fleet template change held by the rollout policy",
	Long: `Posts to /api/v1/apps/{id}/apply.

Under rollout: manual an app with a template change waits as held until this
command (or the API call) grants one apply. Under rollout: canary it lets one
app jump ahead of the staged order. Inspect the pending change first with
tidectl plan APP.

With --all, every app currently held by the rollout policy gets the grant,
skipping the canary soak — the escape hatch for urgent fixes.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client := NewClient()
		if applyAll {
			return applyAllHeld(client)
		}
		if len(args) == 0 {
			return fmt.Errorf("app name required (or use --all)")
		}
		return applyOne(client, args[0])
	},
}

func applyOne(client *APIClient, name string) error {
	app, err := resolveApp(client, name)
	if err != nil {
		return err
	}
	if err := postApply(client, app.ID); err != nil {
		return err
	}
	fmt.Printf("apply queued for %s\n", app.Name)
	return nil
}

func applyAllHeld(client *APIClient) error {
	apps, err := listApps(client)
	if err != nil {
		return err
	}
	held := 0
	failed := 0
	for _, app := range apps {
		if app.Status != "held" {
			continue
		}
		held++
		if err := postApply(client, app.ID); err != nil {
			failed++
			fmt.Printf("apply failed for %s: %v\n", app.Name, err)
			continue
		}
		fmt.Printf("apply queued for %s\n", app.Name)
	}
	if held == 0 {
		fmt.Println("no apps held by the rollout policy")
		return nil
	}
	if failed > 0 {
		return fmt.Errorf("apply failed for %d of %d held apps", failed, held)
	}
	return nil
}

func postApply(client *APIClient, id string) error {
	resp, err := client.Post("/api/v1/apps/"+id+"/apply", map[string]string{})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("API error (%d): %s", resp.StatusCode, string(body))
	}
	return nil
}

func init() {
	applyCmd.Flags().BoolVar(&applyAll, "all", false, "Grant apply to every app held by the rollout policy, skipping the canary soak")
	rootCmd.AddCommand(applyCmd)
}
