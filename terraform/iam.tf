# IAM role for the EC2 instance so the app can read/write cached test PDFs via
# the AWS SDK's default credential chain (instance metadata) — no static
# AWS_ACCESS_KEY_ID/SECRET in .env.
resource "aws_iam_role" "web" {
  name = "${local.name_prefix}-ec2-role"

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Action    = "sts:AssumeRole"
      Effect    = "Allow"
      Principal = { Service = "ec2.amazonaws.com" }
    }]
  })

  tags = {
    Name = "${local.name_prefix}-ec2-role"
  }
}

# Scoped to just this bucket's objects — GetObject also covers HeadObject
# (AWS has no separate HeadObject action).
resource "aws_iam_role_policy" "test_pdfs_access" {
  name = "${local.name_prefix}-test-pdfs-access"
  role = aws_iam_role.web.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["s3:GetObject", "s3:PutObject"]
      Resource = "${aws_s3_bucket.test_pdfs.arn}/*"
    }]
  })
}

data "aws_caller_identity" "current" {}

# The Bulk Upload screen reads PDFs with Amazon Bedrock (Converse needs bedrock:InvokeModel). The default model is
# called through an inference profile (in.anthropic.claude-haiku-5-5), which Bedrock serves from several regions of
# its geography, so the foundation model must be allowed in each region the profile serves from (ap-south-1 and
# ap-south-2) as well as the profile in this account. Only Claude Haiku 5.5 is allowed: another model set in
# BEDROCK_MODEL_ID needs its ARNs added here.
resource "aws_iam_role_policy" "bedrock_invoke" {
  name = "${local.name_prefix}-bedrock-invoke"
  role = aws_iam_role.web.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Action = ["bedrock:InvokeModel"]
      Resource = [
        "arn:aws:bedrock:ap-south-1::foundation-model/anthropic.claude-haiku-5-5",
        "arn:aws:bedrock:ap-south-2::foundation-model/anthropic.claude-haiku-5-5",
        "arn:aws:bedrock:${var.aws_region}:${data.aws_caller_identity.current.account_id}:inference-profile/in.anthropic.claude-haiku-5-5",
      ]
    }]
  })
}

resource "aws_iam_instance_profile" "web" {
  name = "${local.name_prefix}-ec2-profile"
  role = aws_iam_role.web.name
}
