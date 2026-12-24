import importlib.util
import pathlib
import unittest

spec = importlib.util.spec_from_file_location(
    "limit_resets", pathlib.Path(__file__).resolve().parent.parent / "deploy/host/limit-resets.py")
lr = importlib.util.module_from_spec(spec)
spec.loader.exec_module(lr)

DAY = 86400
NOW = 1_800_000_000


def limits(left_days, used=100, window_days=7, resets=1, expires=None, short=None, **credit):
    """An account whose weekly limit ends in left_days."""
    return {
        "rateLimits": {"primary": short, "secondary": {
            "usedPercent": used, "windowDurationMins": window_days * 1440, "resetsAt": NOW + int(left_days * DAY)}},
        "rateLimitResetCredits": {"availableCount": resets, "credits": [
            {"id": f"c{i}", "status": "available", "resetType": "codexRateLimits", "grantedAt": 1,
             "expiresAt": expires, **credit} for i in range(resets)]},
    }


class Decide(unittest.TestCase):
    def use(self, result, hit_at=NOW):
        return lr.decide(result, hit_at, NOW)[0]

    def test_used_up_fast_uses_the_reset(self):
        self.assertTrue(self.use(limits(5)))  # lasted 2 days, 5 left

    def test_used_up_slowly_keeps_it(self):
        self.assertFalse(self.use(limits(2)))  # lasted 5 days, 2 left

    def test_time_since_the_limit_was_hit_does_not_count_as_use(self):
        # Hit after 2 days; 3 days left now.
        self.assertTrue(self.use(limits(3), hit_at=NOW - 2 * DAY))
        self.assertFalse(self.use(limits(3)))

    def test_no_reset_or_no_limit(self):
        self.assertFalse(self.use(limits(5, resets=0)))
        self.assertFalse(self.use(limits(5, used=99)))
        self.assertFalse(self.use(limits(-1)))
        self.assertFalse(self.use({"rateLimits": {}}))

    def test_short_limit_alone_is_not_worth_a_reset(self):
        short = {"usedPercent": 100, "windowDurationMins": 300, "resetsAt": NOW + 4 * 3600}
        self.assertFalse(self.use(limits(5, used=40, short=short)))

    def test_expiring_reset_is_used_and_goes_first(self):
        r = limits(2, resets=2, expires=NOW + 10 * DAY)
        self.assertFalse(self.use(r))
        r["rateLimitResetCredits"]["credits"][1]["expiresAt"] = NOW + DAY
        self.assertEqual(lr.decide(r, NOW, NOW)[:2], (True, "c1"))

    def test_unknown_kind_is_left_alone(self):
        self.assertFalse(self.use(limits(5, resetType="unknown")))

    def test_count_without_details(self):
        r = limits(5)
        r["rateLimitResetCredits"]["credits"] = None
        self.assertEqual(lr.decide(r, NOW, NOW)[:2], (True, None))


class FakeCodex:
    def __init__(self, result, fail=0):
        self.result, self.fail, self.used = result, fail, []

    def call(self, method, params=None):
        if method.endswith("/read"):
            return self.result
        self.used.append(params)
        if self.fail:
            self.fail -= 1
            raise RuntimeError("no answer")
        return {"outcome": "reset"}


class Step(unittest.TestCase):
    def test_dry_run_uses_nothing(self):
        c = FakeCodex(limits(5))
        self.assertIn("would use", lr.step("codex", c, {}, NOW, False, lambda: None))
        self.assertEqual(c.used, [])

    def test_retry_repeats_the_same_attempt(self):
        c, state, saved = FakeCodex(limits(5, resets=2), fail=1), {}, []
        save = lambda: saved.append(state["codex"].get("key"))
        with self.assertRaises(RuntimeError):
            lr.step("codex", c, state, NOW, True, save)
        self.assertEqual(saved, [c.used[0]["idempotencyKey"]])
        c.result["rateLimits"]["secondary"]["resetsAt"] += 7  # the end shifts by seconds between reads
        lr.step("codex", c, state, NOW + 900, True, save)
        self.assertEqual(c.used[0], c.used[1])

    def test_the_next_limit_gets_its_own_attempt(self):
        c, state = FakeCodex(limits(5)), {}
        lr.step("codex", c, state, NOW, True, lambda: None)
        c.result = limits(6.5)
        lr.step("codex", c, state, NOW, True, lambda: None)
        self.assertNotEqual(c.used[0]["idempotencyKey"], c.used[1]["idempotencyKey"])


if __name__ == "__main__":
    unittest.main()
