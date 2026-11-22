"""The shipped routing-policy template must stay valid and agree with the install gate."""
import importlib.util
import json
import pathlib
import re
import unittest

P = pathlib.Path(__file__).resolve().parents[1]
spec = importlib.util.spec_from_file_location('helpers', P / 'lib/setup_helpers.py')
h = importlib.util.module_from_spec(spec)
spec.loader.exec_module(h)

CANDIDATES = {'routine': {'sol', 'sonnet'}, 'deep': {'astra', 'opus'}, 'laborious': {'haiku', 'terra'}}


def template_policy():
    text = (P / 'payload/routing-policy.md').read_text()
    block = re.search(r'<!-- agent-model-routing:v1 -->\s*```json\n(.*?)\n```\s*<!-- /agent-model-routing -->', text, re.S)
    if block is None:
        raise AssertionError('marked policy block missing')
    return json.loads(block.group(1))


class RoutingPolicyTemplateTests(unittest.TestCase):
    def setUp(self):
        self.policy = template_policy()

    def test_template_has_three_roles_each_naming_both_of_its_candidates(self):
        self.assertEqual(set(self.policy['order']), set(CANDIDATES))
        for role, labels in CANDIDATES.items():
            self.assertEqual(set(self.policy['order'][role]), labels)
            self.assertEqual(len(self.policy['order'][role]), 2)

    def test_template_has_six_distinct_model_ids(self):
        models = self.policy['models']
        self.assertEqual(set(models), set().union(*CANDIDATES.values()))
        self.assertEqual(len(set(models.values())), 6)

    def test_agent_roles_only_name_defined_roles(self):
        for role in self.policy['agentRoles'].values():
            self.assertIn(role, CANDIDATES)

    def test_gpt_models_in_the_template_pass_the_install_readiness_gate(self):
        gpt = [m for m in self.policy['models'].values() if m.startswith('gpt-')]
        catalog = {'data': [{'id': m} for m in gpt] + [{'id': 'gpt-claude-ent-6-1-sol-normal'}]}
        health = {'ok': True}
        ready = {'ok': True, 'providers': [{'name': 'pro', 'status': 'ok'}, {'name': 'enterprise', 'status': 'ok'}]}
        h.validate_readiness(health, ready, catalog)


if __name__ == '__main__':
    unittest.main()
