package pdfdoc

import (
	"errors"
	"testing"

	"github.com/rknightion/finstore/internal/pdfdoc/pdfdoctest"
)

func TestReadFontMapBudget(t *testing.T) {
	const cmap = `begincmap
1 begincodespacerange
<00> <FF>
endcodespacerange
1 beginbfchar
<41> <0042>
endbfchar
endcmap
`
	const size = int64(len(cmap))
	text := pdfdoctest.Text(72, 700, 10, "A")
	data := pdfdoctest.Build([][]byte{
		[]byte("% /F1 10 Tf\nBT /F1 9 Tf ET\n" + text), []byte(text),
	}, pdfdoctest.Options{ToUnicode: []byte(cmap)})
	got, err := read(data, size, 3*size)
	if err != nil || len(got) != 2 || got[0].S != "B" || got[1].S != "B" {
		t.Fatalf("at the limits: got %+v, %v, want B on both pages", got, err)
	}
	if got, err := read(data, size-1, 3*size); !errors.Is(err, ErrTooLarge) || got != nil {
		t.Errorf("stream limit: got %+v, %v, want nil, ErrTooLarge", got, err)
	}
	if got, err := read(data, size, 3*size-1); !errors.Is(err, ErrTooLarge) || got != nil {
		t.Errorf("document budget: got %+v, %v, want nil, ErrTooLarge", got, err)
	}
}
