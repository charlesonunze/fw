package fw_test

import (
	"context"
	"fmt"
	"log"
	"log/slog"

	"github.com/charlesonunze/fw"
)

// Users is what the user module offers to other modules.
type Users interface {
	fw.Service
	Email(id string) string
}

type userService struct{}

func (userService) Email(id string) string       { return id + "@example.com" }
func (userService) Name() string                 { return "user" }
func (userService) Health(context.Context) error { return nil }
func (userService) Close() error                 { return nil }

// userModule registers its service as Users.
type userModule struct{}

func (userModule) Name() fw.ModuleName      { return "user" }
func (userModule) Imports() []fw.ModuleName { return nil }

func (userModule) Register(deps *fw.Deps) error {
	return deps.Services.Register(userService{}, fw.As[Users]())
}

func (userModule) Init(context.Context, *fw.Deps) error { return nil }
func (userModule) Health(context.Context) error         { return nil }
func (userModule) Close() error                         { return nil }

// orderModule imports the user module, so it can get Users from fw.
type orderModule struct {
	users Users
	stop  func()
}

func (*orderModule) Name() fw.ModuleName      { return "order" }
func (*orderModule) Imports() []fw.ModuleName { return []fw.ModuleName{"user"} }
func (*orderModule) Register(*fw.Deps) error  { return nil }

func (m *orderModule) Init(_ context.Context, deps *fw.Deps) (err error) {
	m.users, err = fw.GetService[Users](deps.Services)
	return err
}

// Run makes the module an fw.Runner. A real one would take orders until ctx is
// cancelled. This one handles a single order and stops the application.
func (m *orderModule) Run(context.Context) error {
	fmt.Println("receipt sent to", m.users.Email("ada"))
	m.stop()
	return nil
}

func (*orderModule) Health(context.Context) error { return nil }
func (*orderModule) Close() error                 { return nil }

func Example() {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	app := fw.New(fw.Config{Logger: slog.New(slog.DiscardHandler)})
	// The order here doesn't matter: fw starts the user module first, because
	// the order module imports it.
	if err := app.RegisterModules(&orderModule{stop: stop}, userModule{}); err != nil {
		log.Fatal(err)
	}
	if err := app.Start(ctx); err != nil {
		log.Fatal(err)
	}
	// Output: receipt sent to ada@example.com
}
