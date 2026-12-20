package host

import (
	"net/url"
	"path/filepath"
	"strings"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// installImportMeta adds Node's import.meta.dirname and import.meta.filename
// to every module's import.meta, derived from the file: URL the engine has
// already put on import.meta.url. Modules that are not on disk (a URL that
// is not file:, or none) get neither, as in Node.
func installImportMeta(p *driver.Paserati) {
	p.GetVM().SetImportMetaHook(func(_ string, meta *vm.DictObject) {
		v, ok := meta.GetOwn("url")
		if !ok || v.Type() != vm.TypeString {
			return
		}
		u, err := url.Parse(v.ToString())
		if err != nil || u.Scheme != "file" {
			return
		}
		file := filepath.FromSlash(u.Path)
		if strings.TrimSpace(file) == "" {
			return
		}
		meta.SetOwn("dirname", vm.NewString(filepath.Dir(file)))
		meta.SetOwn("filename", vm.NewString(file))
	})
}
