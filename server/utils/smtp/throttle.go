package smtp

import (
	"errors"
	"net/textproto"
	"regexp"
	"strconv"
	"strings"

	"github.com/emersion/go-smtp"
)

var enhancedReply = regexp.MustCompile(`(?m)^[\t ]*([245])\.([0-9]{1,3})\.([0-9]{1,3})(?:\s|$)`)

// IsRateLimited reports a transient SMTP throttle. The outbound transport
// stops MX fallback on these replies instead of hiding them behind another MX.
func IsRateLimited(err error) bool {
	var reply *textproto.Error
	if errors.As(err, &reply) {
		return rateLimitedReply(reply.Code, smtp.EnhancedCodeNotSet, reply.Msg)
	}
	var smtpReply *smtp.SMTPError
	if errors.As(err, &smtpReply) {
		return rateLimitedReply(smtpReply.Code, smtpReply.EnhancedCode, smtpReply.Message)
	}
	return false
}

func rateLimitedReply(code int, enhanced smtp.EnhancedCode, message string) bool {
	switch code {
	case 421:
		return true
	case 450, 451, 452:
	default:
		return false
	}
	text := strings.ToLower(message)
	if strings.Contains(text, "greylist") || strings.Contains(text, "graylist") {
		return false
	}
	if enhanced == smtp.EnhancedCodeNotSet || enhanced == smtp.NoEnhancedCode {
		match := enhancedReply.FindStringSubmatch(message)
		if match == nil {
			return false
		}
		class, _ := strconv.Atoi(match[1])
		subject, _ := strconv.Atoi(match[2])
		detail, _ := strconv.Atoi(match[3])
		enhanced = smtp.EnhancedCode{class, subject, detail}
	}
	return enhanced[0] == 4 && enhanced[1] == 7 && enhanced[2] >= 2
}
