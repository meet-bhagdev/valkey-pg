# Shared settings for the scripts in this directory. Source it, don't run it.
cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1
[ -f .env.sh ] && source .env.sh
export AWS_REGION=${AWS_REGION:-${AWS_DEFAULT_REGION:-$(aws configure get region 2>/dev/null)}}
[ -n "$AWS_REGION" ] || { echo "set AWS_REGION" >&2; exit 1; }
export AWS_DEFAULT_REGION=$AWS_REGION
STACK=${STACK:-valkey-pg-demo}
NAME=${NAME:-valkey-pg-demo-cache}

# Outputs of the demo stack, cached in .stack-outputs (git-ignored).
if [ ! -s .stack-outputs ] || [ "$(head -1 .stack-outputs)" != "# $STACK $AWS_REGION" ]; then
  { echo "# $STACK $AWS_REGION"
    aws cloudformation describe-stacks --stack-name "$STACK" --query 'Stacks[0].Outputs[].[OutputKey,OutputValue]' --output text
  } > .stack-outputs || { echo "stack $STACK not found in $AWS_REGION (make base)" >&2; rm -f .stack-outputs; exit 1; }
fi
out() { awk -v k="$1" '$1==k{print $2}' .stack-outputs; }

replica_instance() { # prints "<instance-id> <private-dns>" of the running Valkey replica proxy
  aws ec2 describe-instances --filters Name=tag:valkey-pg-replica,Values="$NAME" Name=instance-state-name,Values=running \
    --query 'Reservations[0].Instances[0].[InstanceId,PrivateDnsName]' --output text
}
