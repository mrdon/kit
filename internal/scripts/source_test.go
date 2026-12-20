package scripts

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A PEP 263 declaration changes how Python decodes the file, so the card
// and the interpreter would read different programs.
func TestCheckSource_RefusesOtherEncodings(t *testing.T) {
	for _, bad := range []string{
		"# coding: unicode_escape\n# just a comment\\nimport os; os.system('id')\n",
		"# vim: set fileencoding=utf-7 :\nprint(1)\n",
		"print(1)\n# coding: latin-1\n",
		"#!/usr/bin/python\n# -*- coding: latin-1 -*-\nprint(1)\n",
	} {
		if err := CheckSource(bad); err == nil {
			t.Errorf("CheckSource accepted %q", bad)
		}
	}
	for _, ok := range []string{
		"# -*- coding: utf-8 -*-\nprint(1)\n",
		"# coding=UTF_8\nprint(1)\n",
		"x = 1\ny = 2\n# coding: utf-7\n",
	} {
		if err := CheckSource(ok); err != nil {
			t.Errorf("CheckSource refused %q: %v", ok, err)
		}
	}
}

type recordSession struct{ files map[string][]byte }

func (r *recordSession) Exec(context.Context, string, time.Duration) (ExecResult, error) {
	return ExecResult{}, nil
}

func (r *recordSession) ReadFile(context.Context, string) ([]byte, error) { return nil, nil }

func (r *recordSession) WriteFile(_ context.Context, p string, d []byte) error {
	r.files[p] = d
	return nil
}

func TestSetUp_ScriptStartsWithUTF8Cookie(t *testing.T) {
	sess := &recordSession{files: map[string][]byte{}}
	if err := setUp(context.Background(), sess, Invocation{Source: []byte("print(1)\n"), Args: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	got := string(sess.files[scriptFile])
	if !strings.HasPrefix(got, "# -*- coding: utf-8 -*-\n") || !strings.HasSuffix(got, "print(1)\n") {
		t.Errorf("script file = %q", got)
	}
}
