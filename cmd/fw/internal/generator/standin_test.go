package generator

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// billingModule is a hand-written module whose Service uses what a
// generated one doesn't: an embedded interface, unnamed, variadic and named
// parameters, parameters named like what a stub uses, named results,
// methods without an error result, a generic type, a type from another
// package under two names, and errors made both ways.
var billingModule = map[string]string{
	"billing.go": `package billing

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/charlesonunze/fw"
)

// Name identifies the billing module.
const Name fw.ModuleName = "billing"

// Money is an amount in cents.
type Money int64

type (
	// Limit caps spending.
	Limit struct{ Max Money }

	// Status is an account's state.
	Status string
)

// Page is one page of results.
type Page[T any] struct {
	Items []T
	Next  string
}

// Reader reads balances.
type Reader interface {
	Balance(context.Context, string) (Money, error)
}

var (
	// ErrClosed reports a closed account.
	ErrClosed = errors.New("account closed")
	// ErrLimit reports a spend over the limit.
	ErrLimit = fmt.Errorf("over the limit: %w", ErrClosed)

	errInternal  = errors.New("internal")
	defaultLimit = Limit{Max: 100}
)

// Service is the billing capability.
type Service interface {
	fw.Service
	Reader
	Open(ctx context.Context, owners ...string) (*Account, error)
	Status(context.Context, string) (Status, time.Time, error)
	Statement(ctx context.Context, id string) (lines map[string]Money, total Money, err error)
	Notify(ctx context.Context, errors []string, fmt string) error
	Touch(c context.Context) error
	Count() int
	Archive(context.Context, [4]byte) struct{ OK bool }
	History(ctx context.Context) (Page[Account], error)
}

// ledger isn't part of the contract.
type ledger struct{ entries map[string]Money }

// NewService isn't part of the contract.
func NewService() Service { return nil }
`,
	"billing_account.go": `package billing

import clock "time"

// Account is a customer's account.
type Account struct {
	ID      string
	Balance Money // in cents
	Opened  clock.Time
	Limits  []Limit
	Recent  Page[Limit]
}
`,
}

func TestStandInCopiesTheContract(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
	if err := NewModule(io.Discard, "order-item", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ transport, envVar, client string }{
		{"http", "ORDER_ITEM_URL", "Timeout: 10 * time.Second"},
		{"grpc", "ORDER_ITEM_ADDR", `credentials.NewClientTLSFromCert(nil, "")`},
	} {
		t.Run(tt.transport, func(t *testing.T) {
			standIn, err := newStandIn("orderitem", tt.transport)
			if err != nil {
				t.Fatalf("newStandIn() error = %v", err)
			}
			if standIn.envVar != tt.envVar || standIn.display != "order-item" {
				t.Errorf("newStandIn() = %q, %q, want %q, order-item", standIn.envVar, standIn.display, tt.envVar)
			}
			files := map[string]string{}
			for _, file := range standIn.files {
				files[file.path] = string(file.content)
			}
			dir := filepath.Join("internal", "modules", "orderitem")
			for path, wants := range map[string][]string{
				"orderitem_service.go": {
					"// Service is the order-item capability exposed to other modules.\ntype Service interface {",
					"// OrderItem is the module's domain entity.\ntype OrderItem struct {",
					`var ErrNotFound = errors.New("order-item not found")`,
					"\t\"github.com/charlesonunze/fw\"\n",
				},
				"orderitem_client.go": {
					tt.client,
					"func (c *client) GetByID(ctx context.Context, id string) (*OrderItem, error) {",
					"return nil, fmt.Errorf(\"orderitem.GetByID over ",
				},
				"orderitem_module.go": {
					`const Name fw.ModuleName = "order-item"`,
					`os.Getenv("` + tt.envVar + `")`,
					"return deps.Services.Register(m.service, fw.As[Service]())",
				},
			} {
				content, ok := files[filepath.Join(dir, path)]
				if !ok {
					t.Fatalf("no %s among %v", path, files)
				}
				for _, want := range wants {
					if !strings.Contains(content, want) {
						t.Errorf("%s missing %q:\n%s", path, want, content)
					}
				}
			}
			// Only the contract is copied.
			for _, unwanted := range []string{"Repository", "NewService", "NewMemoryRepository"} {
				if content := files[filepath.Join(dir, "orderitem_service.go")]; strings.Contains(content, unwanted) {
					t.Errorf("orderitem_service.go copies %s:\n%s", unwanted, content)
				}
			}
		})
	}
}

// TestStandInsCompile builds the stand-ins of a generated and a hand-written
// module on their own, and runs a test inside each that checks what a
// stand-in does before its calls are written.
func TestStandInsCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping stand-in compilation in short mode")
	}
	t.Setenv("GOWORK", "off")
	root := frameworkRoot(t)
	project := t.TempDir()
	t.Chdir(project)
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	for path, content := range billingModule {
		writeFixture(t, filepath.Join("internal", "modules", "billing", path), content)
	}

	const standInTest = `package PACKAGE

import (
	"errors"
	"strings"
	"testing"

	"github.com/charlesonunze/fw"
)

func TestStandIn(t *testing.T) {
	t.Setenv("ENV", "")
	unset := New()
	err := unset.Register(&fw.Deps{Services: fw.NewServiceRegistry()})
	if err == nil || !strings.Contains(err.Error(), "ENV is not set") {
		t.Fatalf("Register() error = %v, want one naming ENV", err)
	}
	if err := unset.Close(); err != nil {
		t.Errorf("Close() after a failed Register: %v", err)
	}

	t.Setenv("ENV", "ADDRESS")
	module, registry := New(), fw.NewServiceRegistry()
	if err := module.Register(&fw.Deps{Services: registry}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	service, err := fw.GetService[Service](registry)
	if err != nil {
		t.Fatal(err)
	}
	if service.Name() != "PACKAGE" {
		t.Errorf("Name() = %q", service.Name())
	}
	CALL
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("stub error = %v, want errors.ErrUnsupported", err)
	}
	if err := module.Health(t.Context()); err != nil {
		t.Errorf("Health() error = %v", err)
	}
	if err := module.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	EXTRA
}
`
	for _, transport := range []string{"http", "grpc"} {
		t.Run(transport, func(t *testing.T) {
			t.Chdir(project)
			workspace := t.TempDir()
			writeFixture(t, filepath.Join(workspace, "go.mod"), `module example.com/standins

go 1.26.10

require github.com/charlesonunze/fw v0.0.0

replace github.com/charlesonunze/fw => `+root+"\n")
			address, suffix := "http://localhost:1", "_URL"
			if transport == "grpc" {
				address, suffix = "localhost:1", "_ADDR"
			}
			for _, dep := range []struct{ dir, call, extra string }{
				{"user", `_, err = service.GetByID(t.Context(), "1")`, ""},
				{"billing", `_, _, err = service.Status(t.Context(), "1")`, `defer func() {
		if recover() == nil {
			t.Error("Count() didn't panic")
		}
	}()
	service.Count()`},
			} {
				standIn, err := newStandIn(dep.dir, transport)
				if err != nil {
					t.Fatalf("newStandIn(%s) error = %v", dep.dir, err)
				}
				for _, file := range standIn.files {
					writeFixture(t, filepath.Join(workspace, file.path), string(file.content))
				}
				test := strings.NewReplacer(
					"PACKAGE", dep.dir,
					"ENV", strings.ToUpper(dep.dir)+suffix,
					"ADDRESS", address,
					"CALL", dep.call,
					"EXTRA", dep.extra,
				).Replace(standInTest)
				writeFixture(t, filepath.Join(workspace, "internal", "modules", dep.dir, "standin_test.go"), test)
			}
			for _, args := range [][]string{
				{"mod", "tidy"},
				{"vet", "./..."},
				{"test", "-count=1", "./..."},
			} {
				if err := runGo(workspace, args...); err != nil {
					t.Fatalf("go %s in the stand-ins: %v", strings.Join(args, " "), err)
				}
			}
			client, err := os.ReadFile(filepath.Join(workspace, "internal", "modules", "billing", "billing_client.go"))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{
				"func (c *client) Notify(ctx context.Context, _ []string, _ string) error {",
				"func (*client) Touch(c context.Context) error {",
				"func (c *client) Statement(ctx context.Context, id string) (lines map[string]Money, total Money, err error) {",
				"return \"\", *new(time.Time), fmt.Errorf(",
				"return Page[Account]{}, fmt.Errorf(",
				"func (c *client) Archive(context.Context, [4]byte) struct{ OK bool } {\n\tpanic(fmt.Errorf(",
			} {
				if !strings.Contains(string(client), want) {
					t.Errorf("billing_client.go missing %q:\n%s", want, client)
				}
			}
		})
	}
}

func TestNewStandInRejectsWhatItCantCopy(t *testing.T) {
	for _, tt := range []struct{ name, source, want string }{
		{"no service", "package ledger\n\ntype Entry struct{}\n", "it has no Service interface"},
		{"service struct", "package ledger\n\ntype Service struct{}\n", "its Service is not an interface"},
		{
			"foreign interface",
			"package ledger\n\nimport \"io\"\n\ntype Service interface{ io.Closer }\n",
			"its Service embeds io.Closer, whose methods fw can't read",
		},
		{
			"name the stand-in declares",
			"package ledger\n\ntype client struct{}\n\ntype Service interface{ Get() *client }\n",
			"would declare client twice",
		},
		{
			"unclear import",
			"package ledger\n\nimport (\n\t\"example.com/yaml-a\"\n\t\"example.com/yaml-b\"\n)\n\ntype Service interface{ Get() yaml.Node }\n",
			"ledger.go uses yaml, but fw can't tell which import that is",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFixture(t, filepath.Join("internal", "modules", "ledger", "ledger.go"), tt.source)
			if _, err := newStandIn("ledger", "http"); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("newStandIn() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestDecoupleWarnsAboutADependencyWithoutAStandIn(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
	if err := NewModule(io.Discard, "order", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join("internal", "modules", "ledger", "ledger.go"), "package ledger\n\ntype Entry struct{}\n")
	writeFixture(t, filepath.Join("internal", "modules", "order", "order_ledger.go"), `package order

import "example.com/app/internal/modules/ledger"

var _ ledger.Entry
`)
	var summary bytes.Buffer
	if err := DecoupleModule(&summary, "order", "example.com/app", DecoupleConfig{ModulePath: "example.com/order-service", Output: "output", Port: ":8081", Transport: "http", Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"  warn   no stand-in for ledger: it has no Service interface\n",
		": example.com/app/internal/modules/ledger\n",
	} {
		if !strings.Contains(summary.String(), want) {
			t.Errorf("summary missing %q:\n%s", want, summary.String())
		}
	}
	if _, err := os.Stat(filepath.Join("output", "internal", "modules", "ledger")); !os.IsNotExist(err) {
		t.Errorf("wrote a stand-in for ledger: %v", err)
	}
}

// TestDecoupledModuleUsesItsStandIns decouples a module that depends on
// another as modules do, through Imports, Init and the other's types and
// errors, then builds, vets and tests the result.
func TestDecoupledModuleUsesItsStandIns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping decoupled project compilation in short mode")
	}
	t.Setenv("GOWORK", "off")
	root := frameworkRoot(t)
	for _, tt := range []struct{ transport, envVar string }{
		{"http", "USER_URL"},
		{"grpc", "USER_ADDR"},
	} {
		t.Run(tt.transport, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
			cfg := ModuleConfig{Router: routerChi}
			if tt.transport == "grpc" {
				cfg.Transport = ModuleTransportNone
			}
			for _, name := range []string{"user", "order"} {
				if err := NewModule(io.Discard, name, "example.com/app", cfg); err != nil {
					t.Fatal(err)
				}
			}
			if tt.transport == "grpc" {
				writeFixture(t, filepath.Join("internal", "modules", "order", "order_grpc.go"), `package order

import "google.golang.org/grpc"

func (*Module) RegisterGRPC(*grpc.Server) {}
`)
			}
			useUserInOrder(t)

			var summary bytes.Buffer
			if err := DecoupleModule(&summary, "order", "example.com/app", DecoupleConfig{ModulePath: "example.com/order-service", Output: "output", Port: ":8081", Transport: tt.transport, Router: routerChi, LocalFW: root}); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(summary.String(), "warn") {
				t.Errorf("summary warns:\n%s", summary.String())
			}
			if want := "and set " + tt.envVar + " to its address."; !strings.Contains(summary.String(), want) {
				t.Errorf("summary missing %q:\n%s", want, summary.String())
			}
			for path, wants := range map[string][]string{
				filepath.Join("internal", "modules", "order", "order_module.go"): {`"example.com/order-service/internal/modules/user"`},
				filepath.Join("internal", "modules", "order", "order_users.go"):  {`"example.com/order-service/internal/modules/user"`},
				modulesFile: {`"example.com/order-service/internal/modules/user"`, "order.New(),\n\t\tuser.New(),\n"},
			} {
				content, err := os.ReadFile(filepath.Join("output", path))
				if err != nil {
					t.Fatal(err)
				}
				for _, want := range wants {
					if !strings.Contains(string(content), want) {
						t.Errorf("%s missing %q:\n%s", path, want, content)
					}
				}
			}
			for _, args := range [][]string{
				{"mod", "tidy"},
				{"build", "./..."},
				{"vet", "./..."},
				{"test", "-count=1", "./..."},
			} {
				if err := runGo("output", args...); err != nil {
					t.Fatalf("go %s in the decoupled service: %v", strings.Join(args, " "), err)
				}
			}
		})
	}
}

// useUserInOrder makes the generated order module depend on the user
// module: it imports it, resolves its service in Init, and uses its types
// and errors.
func useUserInOrder(t *testing.T) {
	t.Helper()
	path := filepath.Join("internal", "modules", "order", "order_module.go")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	updated := string(content)
	for _, edit := range []struct{ old, new string }{
		{"\t\"github.com/charlesonunze/fw\"\n)", "\t\"github.com/charlesonunze/fw\"\n\n\t\"example.com/app/internal/modules/user\"\n)"},
		{"\tlogger  *slog.Logger\n}", "\tlogger  *slog.Logger\n\tusers   user.Service\n}"},
		{"Imports() []fw.ModuleName { return nil }", "Imports() []fw.ModuleName { return []fw.ModuleName{user.Name} }"},
		{"func (m *Module) Init(context.Context, *fw.Deps) error { return nil }", `func (m *Module) Init(_ context.Context, deps *fw.Deps) error {
	users, err := fw.GetService[user.Service](deps.Services)
	if err != nil {
		return err
	}
	m.users = users
	return nil
}`},
	} {
		if !strings.Contains(updated, edit.old) {
			t.Fatalf("%s has no %q:\n%s", path, edit.old, updated)
		}
		updated = strings.Replace(updated, edit.old, edit.new, 1)
	}
	writeFixture(t, path, updated)
	writeFixture(t, filepath.Join("internal", "modules", "order", "order_users.go"), `package order

import (
	"context"
	"errors"

	"example.com/app/internal/modules/user"
)

// owner returns the user who placed an order, or user.ErrNotFound.
func (m *Module) owner(ctx context.Context, id string) (*user.User, error) {
	found, err := m.users.GetByID(ctx, id)
	if errors.Is(err, user.ErrNotFound) {
		return nil, err
	}
	return found, err
}
`)
}

func TestDecoupleReportsWhatTheStandInsLack(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
	for _, name := range []string{"user", "order"} {
		if err := NewModule(io.Discard, name, "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
			t.Fatal(err)
		}
	}
	writeFixture(t, filepath.Join("internal", "modules", "order", "order_users.go"), `package order

import (
	"example.com/app/internal/modules/user"
	userpb "example.com/app/internal/modules/user/pb"
)

func users() user.Service {
	return user.NewService(user.NewMemoryRepository())
}

func shadowed() string {
	user := struct{ Email string }{}
	return user.Email
}

var _ *userpb.User
`)
	writeFixture(t, filepath.Join("internal", "modules", "order", "order_alias_test.go"), `package order

import u "example.com/app/internal/modules/user"

var _ = u.NewMemoryRepository
var _ u.User
`)
	var summary bytes.Buffer
	if err := DecoupleModule(&summary, "order", "example.com/app", DecoupleConfig{ModulePath: "example.com/order-service", Output: "output", Port: ":8081", Transport: "http", Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	users := filepath.Join("output", "internal", "modules", "order", "order_users.go")
	for _, want := range []string{
		"  warn   copied Go files use what the stand-ins don't declare:\n",
		users + ":9: user.NewService\n",
		users + ":9: user.NewMemoryRepository\n",
		filepath.Join("output", "internal", "modules", "order", "order_alias_test.go") + ":5: u.NewMemoryRepository\n",
		// Rewriting the user import sorts it after this one.
		users + ":4: example.com/app/internal/modules/user/pb\n",
		"Add what the lines listed above use to the stand-ins, or change those lines.",
	} {
		if !strings.Contains(summary.String(), want) {
			t.Errorf("summary missing %q:\n%s", want, summary.String())
		}
	}
	for _, unwanted := range []string{"user.Service", "user.Email", "u.User", ": example.com/app/internal/modules/user\n"} {
		if strings.Contains(summary.String(), unwanted) {
			t.Errorf("summary reports %q:\n%s", unwanted, summary.String())
		}
	}
}
