package controllers

import (
	"net/http"

	"github.com/Jinnrry/pmail/dto/response"
	"github.com/Jinnrry/pmail/services/setup/ssl"
	"github.com/Jinnrry/pmail/utils/context"
)

func AdminTLSStatus(ctx *context.Context, w http.ResponseWriter, _ *http.Request) {
	if !adminOnly(ctx, w) {
		return
	}
	response.NewSuccessResponse(ssl.Status()).FPrint(w)
}
