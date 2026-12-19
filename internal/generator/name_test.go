package generator

import (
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

func TestModuleNamesReadsWordsFromConstName(t *testing.T) {
	tests := []struct {
		name, source string
	}{
		{"typed", "package orderitem\n\nconst Name fw.ModuleName = \"order-item\"\n"},
		{"block", "package orderitem\n\nconst (\n\tVersion = 1\n\tName = \"order-item\"\n)\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFixture(t, filepath.Join("internal", "modules", "orderitem", "orderitem_module.go"), tt.source)
			for _, input := range []string{"orderitem", "order-item", "order_item"} {
				got, err := moduleNames(input)
				if err != nil {
					t.Fatalf("moduleNames(%q) error = %v", input, err)
				}
				if got.Pascal != "OrderItem" || got.Kebab != "order-item" || got.Package != "orderitem" {
					t.Fatalf("moduleNames(%q) = %+v, want the words of const Name", input, got)
				}
			}
		})
	}
}

func TestModuleNamesErrors(t *testing.T) {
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
			name:  "directory from an older fw",
			files: map[string]string{"order_item/order_item_module.go": "package order_item\n"},
			input: "order-item",
			want:  "was made by an older fw: rename the directory, its package and its file prefixes to orderitem",
		},
		{
			name:  "no const Name",
			files: map[string]string{"orderitem/orderitem_module.go": "package orderitem\n"},
			input: "orderitem",
			want:  `declares no const Name: add const Name fw.ModuleName = "orderitem"`,
		},
		{
			name: "const Name only in a test",
			files: map[string]string{
				"orderitem/orderitem_module.go":      "package orderitem\n",
				"orderitem/orderitem_module_test.go": "package orderitem\n\nconst Name = \"order-item\"\n",
			},
			input: "order-item",
			want:  "declares no const Name",
		},
		{
			name:  "const Name for another package",
			files: map[string]string{"orderitem/orderitem_module.go": "package orderitem\n\nconst Name = \"user\"\n"},
			input: "orderitem",
			want:  `const Name "user" in ` + filepath.Join("internal", "modules", "orderitem") + " doesn't match its package orderitem",
		},
		{
			name:  "invalid const Name",
			files: map[string]string{"orderitem/orderitem_module.go": "package orderitem\n\nconst Name = \"Order Item\"\n"},
			input: "orderitem",
			want:  "const Name in " + filepath.Join("internal", "modules", "orderitem") + ": invalid name",
		},
		{
			name:  "const Name that isn't a literal",
			files: map[string]string{"orderitem/orderitem_module.go": "package orderitem\n\nconst Name = prefix + \"item\"\n"},
			input: "orderitem",
			want:  "must be a string literal",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			for path, content := range tt.files {
				writeFixture(t, filepath.Join("internal", "modules", filepath.FromSlash(path)), content)
			}
			_, err := moduleNames(tt.input)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("moduleNames(%q) error = %v, want %q", tt.input, err, tt.want)
			}
		})
	}
}
