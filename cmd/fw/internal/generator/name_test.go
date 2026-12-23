package generator

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseNameDerivesEveryForm(t *testing.T) {
	tests := []struct {
		input string
		want  names
	}{
		{"user", names{Package: "user", Pascal: "User", Kebab: "user", Camel: "user"}},
		{"order-item", names{Package: "orderitem", Pascal: "OrderItem", Kebab: "order-item", Camel: "orderItem"}},
		{"order_item", names{Package: "orderitem", Pascal: "OrderItem", Kebab: "order-item", Camel: "orderItem"}},
		{"orderitem", names{Package: "orderitem", Pascal: "Orderitem", Kebab: "orderitem", Camel: "orderitem"}},
		{"http-client", names{Package: "httpclient", Pascal: "HTTPClient", Kebab: "http-client", Camel: "httpClient"}},
		{"user-id", names{Package: "userid", Pascal: "UserID", Kebab: "user-id", Camel: "userID"}},
		{"api", names{Package: "api", Pascal: "API", Kebab: "api", Camel: "api"}},
		{"oauth2", names{Package: "oauth2", Pascal: "Oauth2", Kebab: "oauth2", Camel: "oauth2"}},
		{"s3-bucket", names{Package: "s3bucket", Pascal: "S3Bucket", Kebab: "s3-bucket", Camel: "s3Bucket"}},
		{"order-2", names{Package: "order2", Pascal: "Order2", Kebab: "order-2", Camel: "order2"}},
		{strings.Repeat("a", maxNameLength), names{
			Package: strings.Repeat("a", maxNameLength),
			Pascal:  "A" + strings.Repeat("a", maxNameLength-1),
			Kebab:   strings.Repeat("a", maxNameLength),
			Camel:   strings.Repeat("a", maxNameLength),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := parseName(tt.input)
			if err != nil {
				t.Fatalf("parseName(%q) error = %v", tt.input, err)
			}
			tt.want.Dir = tt.want.Package
			if got != tt.want {
				t.Fatalf("parseName(%q) = %+v, want %+v", tt.input, got, tt.want)
			}
		})
	}
}

func TestParseNameRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		input, want string
	}{
		{"", "use 1-64 characters"},
		{strings.Repeat("a", maxNameLength+1), "use 1-64 characters"},
		{"OrderItem", "use lowercase words separated by hyphens, such as order-item"},
		{"order item", "use lowercase words separated by hyphens"},
		{"order--item", "use lowercase words separated by hyphens"},
		{"order-", "use lowercase words separated by hyphens"},
		{"../user", "use lowercase words separated by hyphens"},
		{"user/service", "use lowercase words separated by hyphens"},
		{"usér", "use lowercase words separated by hyphens"},
		{"2fa", "start with a lowercase letter"},
		{"-order", "start with a lowercase letter"},
		{"for", "its package name for is a Go keyword"},
		{"go-to", "its package name goto is a Go keyword"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			_, err := parseName(tt.input)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("parseName(%q) error = %v, want %q", tt.input, err, tt.want)
			}
		})
	}
}

func TestExistingModuleReadsNamesFromCode(t *testing.T) {
	const service = `package %s

import "context"

type Service interface {
	Create(ctx context.Context, entity *%s) error
}
`
	tests := []struct {
		name   string
		files  map[string]string
		inputs []string
		want   names
	}{
		{
			name:   "made by fw",
			files:  map[string]string{"orderitem/orderitem_service.go": fmt.Sprintf(service, "orderitem", "OrderItem")},
			inputs: []string{"orderitem", "order-item", "order_item"},
			want:   names{Package: "orderitem", Dir: "orderitem", Pascal: "OrderItem", Kebab: "order-item", Camel: "orderItem"},
		},
		{
			name:   "made by fw v0.5",
			files:  map[string]string{"order_item/order_item_module.go": fmt.Sprintf(service, "order_item", "OrderItem")},
			inputs: []string{"order-item", "order_item"},
			want:   names{Package: "order_item", Dir: "order_item", Pascal: "OrderItem", Kebab: "order-item", Camel: "orderItem"},
		},
		{
			name: "renamed by its author",
			files: map[string]string{
				"orders/module.go":   "package order\n\nconst Name = prefix + \"orders\"\n",
				"orders/contract.go": fmt.Sprintf(service, "order", "Parcel"),
			},
			inputs: []string{"orders"},
			want:   names{Package: "order", Dir: "orders", Pascal: "Parcel", Kebab: "parcel", Camel: "parcel"},
		},
		{
			name:   "an initialism",
			files:  map[string]string{"httpclient/client.go": fmt.Sprintf(service, "httpclient", "HTTPClient")},
			inputs: []string{"http-client"},
			want:   names{Package: "httpclient", Dir: "httpclient", Pascal: "HTTPClient", Kebab: "http-client", Camel: "httpClient"},
		},
		{
			name:   "no entity to create",
			files:  map[string]string{"tag/tag.go": "package tag\n\ntype Service interface{ Create(label string) error }\n"},
			inputs: []string{"tag"},
			want:   names{Package: "tag", Dir: "tag", Pascal: "Tag", Kebab: "tag", Camel: "tag"},
		},
		{
			name: "a script in the module's directory",
			files: map[string]string{
				"tag/tag.go":  "package tag\n",
				"tag/seed.go": "//go:build ignore\n\npackage main\n\ntype Service interface{ Create(*Seed) error }\n",
				"tag/a.go":    "package tag\n",
			},
			inputs: []string{"tag"},
			want:   names{Package: "tag", Dir: "tag", Pascal: "Tag", Kebab: "tag", Camel: "tag"},
		},
		{
			name:   "no Service interface",
			files:  map[string]string{"audit/audit.go": "package audit\n"},
			inputs: []string{"audit"},
			want:   names{Package: "audit", Dir: "audit", Pascal: "Audit", Kebab: "audit", Camel: "audit"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			for path, content := range tt.files {
				writeFixture(t, filepath.Join("internal", "modules", filepath.FromSlash(path)), content)
			}
			for _, input := range tt.inputs {
				got, err := existingModule(input)
				if err != nil {
					t.Fatalf("existingModule(%q) error = %v", input, err)
				}
				if got.names != tt.want {
					t.Fatalf("existingModule(%q) = %+v, want %+v", input, got.names, tt.want)
				}
			}
		})
	}
}

func TestExistingModuleErrors(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		input string
		want  string
	}{
		{
			name:  "missing module",
			input: "order-item",
			want:  "module \"order-item\" not found at " + filepath.Join("internal", "modules", "orderitem"),
		},
		{
			name: "two directories it could be",
			files: map[string]string{
				"orderitem/orderitem.go":   "package orderitem\n",
				"order_item/order_item.go": "package order_item\n",
			},
			input: "order-item",
			want:  `module "order-item" could be any of orderitem, order_item: give its directory's name`,
		},
		{
			name:  "no Go files",
			files: map[string]string{"orderitem/README.md": "notes\n"},
			input: "orderitem",
			want:  "module " + filepath.Join("internal", "modules", "orderitem") + " has no Go files",
		},
		{
			name:  "invalid Go",
			files: map[string]string{"orderitem/orderitem.go": "package orderitem\n\nfunc {\n"},
			input: "orderitem",
			want:  "parse " + filepath.Join("internal", "modules", "orderitem", "orderitem.go"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			for path, content := range tt.files {
				writeFixture(t, filepath.Join("internal", "modules", filepath.FromSlash(path)), content)
			}
			_, err := existingModule(tt.input)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("existingModule(%q) error = %v, want %q", tt.input, err, tt.want)
			}
		})
	}
}

func TestTypeWords(t *testing.T) {
	for name, want := range map[string]string{
		"User":       "user",
		"OrderItem":  "order-item",
		"HTTPClient": "http-client",
		"UserID":     "user-id",
		"IDToken":    "id-token",
		"S3Bucket":   "s3-bucket",
		"Oauth2":     "oauth2",
		"JSON":       "json",
		"orderItem":  "order-item",
	} {
		if got := strings.Join(typeWords(name), "-"); got != want {
			t.Errorf("typeWords(%q) = %q, want %q", name, got, want)
		}
	}
}
