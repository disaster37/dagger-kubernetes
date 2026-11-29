<template>
  <div>
    <OrgSubnav />
    <div class="mb-4">
      <h1 class="mb-2 text-2xl font-semibold">Integrations</h1>
      <p class="max-w-[760px] text-[13px] text-muted">
        Connect {{ slug }} to a forge so pushes, pull requests, and releases can trigger
        Cloud Checks and workflows.
      </p>
    </div>

    <div class="grid gap-3 md:grid-cols-3">
      <UCard v-for="provider in providers" :key="provider.id">
        <template #header>
          <div class="flex items-center justify-between gap-2">
            <h2 class="font-semibold">{{ provider.label }}</h2>
            <UIcon :name="provider.icon" class="size-5 text-muted" />
          </div>
        </template>
        <p class="text-[13px] text-muted">{{ provider.description }}</p>
        <template #footer>
          <UButton :to="`/orgs/${slug}/integrations/${provider.id}`" variant="soft" block>
            Configure {{ provider.label }}
          </UButton>
        </template>
      </UCard>
    </div>
  </div>
</template>

<script setup lang="ts">
const route = useRoute()
const slug = computed(() => String(route.params.org ?? ''))

const providers = [
  {
    id: 'github',
    label: 'GitHub',
    icon: 'i-lucide-github',
    description: 'GitHub.com or GitHub Enterprise Server: org accounts, repository claims, and an optional org-level webhook bridge.',
  },
  {
    id: 'gitlab',
    label: 'GitLab',
    icon: 'i-lucide-gitlab',
    description: 'GitLab project webhooks with a sealed access token.',
  },
  {
    id: 'gitea',
    label: 'Gitea',
    icon: 'i-lucide-git-fork',
    description: 'Gitea repository webhooks with a sealed access token.',
  },
]
</script>
