/*
 * Test-only PostgreSQL module that registers a real yb_amp.test_marker setting, so that a stock
 * PostgreSQL server passes voyager's YugabyteDB AMP identity check (a yb_amp.* row in pg_settings).
 * A placeholder set with -c is not enough: PostgreSQL hides placeholders from pg_settings.
 */
#include "postgres.h"
#include "fmgr.h"
#include "utils/guc.h"

PG_MODULE_MAGIC;

static bool test_marker = true;

void _PG_init(void);

void
_PG_init(void)
{
	DefineCustomBoolVariable("yb_amp.test_marker",
							 "Marks this test server as a fake YugabyteDB AMP endpoint.",
							 NULL,
							 &test_marker,
							 true,
							 PGC_SUSET,
							 0,
							 NULL, NULL, NULL);
	MarkGUCPrefixReserved("yb_amp");
}
