package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorkerEnvironmentNamesTheProject(t *testing.T) {
	projects := t.TempDir()
	inside := filepath.Join(projects, "study42")
	elsewhere := filepath.Join(t.TempDir(), "mine")
	for _, folder := range []string{inside, elsewhere} {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The projects folder through a link still names the project by its name.
	link := filepath.Join(t.TempDir(), "projects-link")
	if err := os.Symlink(projects, link); err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct{ state, projects, name, argument string }{
		{inside, projects, "study42", "study42"},
		{inside, link, "study42", "study42"},
		{elsewhere, projects, "mine", elsewhere},
		{inside, "", "study42", inside},
	} {
		values := WorkerEnvironment(WorkerSettings{HostState: check.state, ProjectsDir: check.projects})
		if values["CODEFLOWER_PROJECT"] != check.name || values["CODEFLOWER_PROJECT_ARG"] != check.argument {
			t.Errorf("%s in %q: project %q, argument %q; want %q, %q", check.state, check.projects,
				values["CODEFLOWER_PROJECT"], values["CODEFLOWER_PROJECT_ARG"], check.name, check.argument)
		}
	}
	if values := WorkerEnvironment(WorkerSettings{}); values["CODEFLOWER_PROJECT"] != "" {
		t.Errorf("no state, but CODEFLOWER_PROJECT = %q", values["CODEFLOWER_PROJECT"])
	}
}
