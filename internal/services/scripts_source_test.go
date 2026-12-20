package services

import "testing"

func TestCheckSource_RefusesEncodingDeclaration(t *testing.T) {
	for _, bad := range []string{
		"# coding: unicode_escape\n# just a comment\\nimport os; os.system('id')\n",
		"# vim: set fileencoding=utf-7 :\nprint(1)\n",
	} {
		if err := checkSource(bad); err == nil {
			t.Errorf("checkSource accepted %q", bad)
		}
	}
	if err := checkSource("# -*- coding: utf-8 -*-\nprint(1)\n"); err != nil {
		t.Errorf("checkSource refused a utf-8 declaration: %v", err)
	}
}
