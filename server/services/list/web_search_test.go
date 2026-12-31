package list_test

import (
	"database/sql"
	"reflect"
	"testing"

	"github.com/Jinnrry/pmail/consts"
	"github.com/Jinnrry/pmail/dto"
	"github.com/Jinnrry/pmail/models"
	"github.com/Jinnrry/pmail/services/list"
	"github.com/Jinnrry/pmail/services/mailaddress"
	pctx "github.com/Jinnrry/pmail/utils/context"
)

func TestWebSearchFieldsAndLiteralSubstring(t *testing.T) {
	e := listDB(t)
	fixtures := []models.Email{
		{Id: 1, Subject: "sUBject-NeeDLE 中文 100%_!"},
		{Id: 2, Text: sql.NullString{String: "bODy-NEedle 中文", Valid: true}},
		{Id: 3, FromName: "näme-NEedle"},
		{Id: 4, FromAddress: "ADdress-NEedle@Example.test"},
		{Id: 5, To: `[{"Name":"To-NEedle","EmailAddress":"user@example.test"}]`},
		{Id: 6, Cc: `[{"Name":"HiddenName","EmailAddress":"cC-NEedle@example.test"}]`},
		{Id: 7, Html: sql.NullString{String: "<p>hTMl-Needle</p>", Valid: true}},
		{Id: 8, Subject: "decoy 100xx!"},
		{Id: 9, Subject: `literal back\slash with %`},
	}
	for i := range fixtures {
		if _, err := e.Insert(&fixtures[i], &models.UserEmail{UserID: 1, EmailID: fixtures[i].Id}); err != nil {
			t.Fatal(err)
		}
	}
	ctx := &pctx.Context{Context: t.Context(), UserID: 1}
	inbox := dto.SearchTag{Type: consts.EmailTypeReceive, Status: -1, GroupId: 0}
	for _, tt := range []struct {
		keyword string
		ids     []int
	}{
		{"SUBJECT-needle", []int{1}}, {"BODY-needle", []int{2}}, {"ME-needle", []int{3}},
		{"address-needle@example.TEST", []int{4}}, {"TO-needle", []int{5}}, {"CC-needle", []int{6}},
		{"中文", []int{2, 1}}, {"%_!", []int{1}}, {"_", []int{1}}, {"%", []int{9, 1}},
		{"!", []int{8, 1}}, {`back\slash`, []int{9}}, {"html-needle", []int{}},
	} {
		assertSearch(t, ctx, inbox, tt.keyword, tt.ids)
	}
	rows, total, err := list.WebPage(ctx, inbox, "NEEDLE", list.MailCursor{}, 0, 2, true)
	if err != nil || total != 6 || len(rows) != 2 || rows[0].Id != 6 || rows[1].Id != 5 {
		t.Fatalf("first search page: %v total=%d err=%v", rows, total, err)
	}
	cursor, err := list.DecodeCursor(list.EncodeCursor(rows[1]))
	if err != nil {
		t.Fatal(err)
	}
	rows, total, err = list.WebPage(ctx, inbox, "needle", cursor, 0, 4, true)
	if err != nil || total != 6 || len(rows) != 4 || rows[0].Id != 4 || rows[3].Id != 1 {
		t.Fatalf("second search page: %v total=%d err=%v", rows, total, err)
	}
}

func assertSearch(t *testing.T, ctx *pctx.Context, tag dto.SearchTag, keyword string, want []int, filters ...mailaddress.Filter) {
	t.Helper()
	rows, total, err := list.WebPage(ctx, tag, keyword, list.MailCursor{}, 0, 25, true, filters...)
	ids := make([]int, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.Id)
	}
	if err != nil || total != int64(len(want)) || !reflect.DeepEqual(ids, want) {
		t.Fatalf("search %q user %d: got %v total=%d err=%v, want %v", keyword, ctx.UserID, ids, total, err, want)
	}
}

func TestWebSearchBccOwnershipAndMailboxFilters(t *testing.T) {
	e := listDB(t)
	owner := &pctx.Context{Context: t.Context(), UserID: 1}
	recipient := &pctx.Context{Context: t.Context(), UserID: 2}
	const folderID = 8
	bcc := `[{"EmailAddress":"hidden-token@example.test"}]`
	for i, status := range []int8{consts.EmailStatusSent, consts.EmailStatusSent, consts.EmailStatusDeliveryPending} {
		id := i + 1
		msg := &models.Email{Id: id, Type: consts.EmailTypeSend, Status: status, SendUserID: 1, Subject: "VISIBLE-FILTER", Bcc: bcc}
		from := &models.UserEmail{UserID: 1, EmailID: id, Status: status, IsStarred: true}
		if i == 1 {
			from.Status, from.GroupId = consts.EmailStatusDel, models.Deleted
		}
		// Even a recipient link moved into Sent is not proof of authorship.
		to := &models.UserEmail{UserID: 2, EmailID: id, Status: consts.EmailStatusSent, GroupId: models.Sent, IsStarred: true}
		if _, err := e.Insert(msg, from, to); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.Insert(&models.Email{Id: 10, SendUserID: 2, Subject: "VISIBLE-FILTER", Bcc: bcc}); err != nil {
		t.Fatal(err)
	}
	for _, link := range []models.UserEmail{
		{UserID: 2, EmailID: 10, GroupId: folderID},
		{UserID: 2, EmailID: 10, GroupId: models.INBOX, IsStarred: true, CatchAllAddresses: sql.NullString{String: `["catch@example.test"]`, Valid: true}},
		{UserID: 2, EmailID: 10, GroupId: models.INBOX, IsStarred: true, CatchAllAddresses: sql.NullString{String: `["catch@example.test"]`, Valid: true}},
	} {
		if _, err := e.Insert(&link); err != nil {
			t.Fatal(err)
		}
	}
	sent := dto.SearchTag{Type: consts.EmailTypeSend, Status: -1, GroupId: -1}
	stars := dto.SearchTag{Starred: true, Type: -1, Status: -1, GroupId: -1}
	trash := dto.SearchTag{Type: -1, Status: consts.EmailStatusDel, GroupId: models.Deleted}
	folder := dto.SearchTag{Type: -1, Status: -1, GroupId: folderID}
	assertSearch(t, owner, sent, "HIDDEN-TOKEN", []int{1})
	assertSearch(t, owner, trash, "HIDDEN-TOKEN", []int{2})
	assertSearch(t, recipient, sent, "HIDDEN-TOKEN", []int{})
	assertSearch(t, recipient, stars, "HIDDEN-TOKEN", []int{})
	assertSearch(t, recipient, folder, "HIDDEN-TOKEN", []int{})
	assertSearch(t, recipient, stars, "VISIBLE-FILTER", []int{10}, mailaddress.Filter{Other: true})
	assertSearch(t, recipient, stars, "VISIBLE-FILTER", []int{}, mailaddress.Filter{ID: 333})
	assertSearch(t, recipient, folder, "VISIBLE-FILTER", []int{10})
}

func TestWebSearchMatchesRecipientValuesNotJSONLabels(t *testing.T) {
	e := listDB(t)
	owner := &pctx.Context{Context: t.Context(), UserID: 1}
	recipient := &pctx.Context{Context: t.Context(), UserID: 2}
	fixtures := []models.Email{
		{Id: 1, To: `[{"EmailAddress":"alpha@example.test","Name":"张三"}]`, Cc: `[{"EmailAddress":"beta@example.test","Name":"李四"}]`},
		{Id: 2, To: `[{"EmailAddress":"beta@example.test","Name":"Name"}]`},
		{Id: 3, To: `[{"EmailAddress":"Team-EmailAddress@example.test","Name":"王五"}]`},
		{Id: 4, Cc: `[{"EmailAddress":"gamma@example.test","Name":"Email"}]`},
		{Id: 5, Type: consts.EmailTypeSend, Status: consts.EmailStatusSent, SendUserID: 1,
			Bcc: `[{"EmailAddress":"hidden@example.test","Name":"赵六"}]`},
		{Id: 6, Type: consts.EmailTypeSend, Status: consts.EmailStatusSent, SendUserID: 1,
			Bcc: `[{"EmailAddress":"hidden@example.test","Name":"EmailAddress"}]`},
	}
	for i := range fixtures {
		msg := &fixtures[i]
		if _, err := e.Insert(msg, &models.UserEmail{UserID: 1, EmailID: msg.Id, Status: msg.Status}); err != nil {
			t.Fatal(err)
		}
		if msg.Type == consts.EmailTypeSend {
			if _, err := e.Insert(&models.UserEmail{UserID: 2, EmailID: msg.Id, Status: consts.EmailStatusSent}); err != nil {
				t.Fatal(err)
			}
		}
	}
	inbox := dto.SearchTag{Type: consts.EmailTypeReceive, Status: -1}
	sent := dto.SearchTag{Type: consts.EmailTypeSend, Status: -1, GroupId: -1}
	for _, tt := range []struct {
		keyword string
		ids     []int
	}{
		{"name", []int{2}}, {"email", []int{4, 3}}, {"emailaddress", []int{3}}, {"address", []int{3}},
		{"张三", []int{1}}, {"李四", []int{1}},
	} {
		assertSearch(t, owner, inbox, tt.keyword, tt.ids)
	}
	assertSearch(t, owner, sent, "name", []int{})
	assertSearch(t, owner, sent, "email", []int{6})
	assertSearch(t, owner, sent, "EMAILADDRESS", []int{6})
	assertSearch(t, owner, sent, "赵六", []int{5})
	assertSearch(t, recipient, sent, "emailaddress", []int{})
	assertSearch(t, recipient, sent, "赵六", []int{})
}
